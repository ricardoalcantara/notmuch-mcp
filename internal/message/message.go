// Package message validates an email and builds it once, so that the bytes
// that are previewed are the bytes that are sent.
package message

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"strings"
	"time"
	"unicode/utf8"
)

// Attachment is one file of a Draft.
type Attachment struct {
	Filename      string
	ContentType   string
	ContentBase64 string
}

// Draft is what the agent asks to send.
type Draft struct {
	To, Cc, Bcc []string
	Subject     string
	Text        string
	HTML        string
	Attachments []Attachment
}

// Preview describes a built message completely, except for the attachments'
// content, which is identified by its hash.
type Preview struct {
	Account      string              `json:"account" jsonschema:"The configured account that it will be sent from."`
	From         string              `json:"from"`
	To           []string            `json:"to"`
	Cc           []string            `json:"cc"`
	Bcc          []string            `json:"bcc" jsonschema:"Recipients hidden from everyone else. They are not in the message headers."`
	Subject      string              `json:"subject"`
	Text         string              `json:"text"`
	HTML         string              `json:"html" jsonschema:"HTML source. Most mail clients show it instead of the text. Empty if there is none."`
	Attachments  []AttachmentPreview `json:"attachments"`
	MessageBytes int                 `json:"message_bytes" jsonschema:"Size of the whole encoded message."`
}

// AttachmentPreview identifies one attachment.
type AttachmentPreview struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	SizeBytes   int    `json:"size_bytes"`
	SHA256      string `json:"sha256"`
}

// Message is ready to send.
type Message struct {
	From       string   // envelope sender
	Recipients []string // envelope recipients: to, cc and bcc
	Raw        []byte   // the exact message, with CRLF line endings
	Preview    Preview
}

// Builder holds what the configuration decides, not the agent.
type Builder struct {
	Account       string // only for the preview
	From          mail.Address
	MaxBytes      int
	MaxRecipients int
	Now           func() time.Time
}

type file struct {
	AttachmentPreview
	data []byte
}

// Build validates d and returns the finished message. Its errors never repeat
// the content of the email.
func (b Builder) Build(d Draft) (*Message, error) {
	recipients, err := b.recipients(d)
	if err != nil {
		return nil, err
	}
	subject := strings.TrimSpace(d.Subject)
	if subject == "" {
		return nil, errors.New("subject: is required")
	}
	if utf8.RuneCountInString(subject) > maxSubjectRunes {
		return nil, fmt.Errorf("subject: must have at most %d characters", maxSubjectRunes)
	}
	if err := ValidateHeaderText(d.Subject); err != nil {
		return nil, fmt.Errorf("subject: %w", err)
	}
	text, html := unixLines(d.Text), unixLines(d.HTML)
	if text == "" {
		return nil, errors.New("text: is required")
	}
	if err := validateBody(text); err != nil {
		return nil, fmt.Errorf("text: %w", err)
	}
	if err := validateBody(html); err != nil {
		return nil, fmt.Errorf("html: %w", err)
	}
	files := make([]file, 0, len(d.Attachments))
	for i, a := range d.Attachments {
		f, err := decodeAttachment(a)
		if err != nil {
			return nil, fmt.Errorf("attachments[%d]: %w", i, err)
		}
		files = append(files, f)
	}

	raw, err := b.encode(d, subject, text, html, files)
	if err != nil {
		return nil, err
	}
	if len(raw) > b.MaxBytes {
		return nil, fmt.Errorf("the encoded message has %d bytes and the limit is %d; attachments grow by about 37%% when encoded", len(raw), b.MaxBytes)
	}

	p := Preview{
		Account:      b.Account,
		From:         b.From.Address,
		To:           append([]string{}, d.To...),
		Cc:           append([]string{}, d.Cc...),
		Bcc:          append([]string{}, d.Bcc...),
		Subject:      subject,
		Text:         text,
		HTML:         html,
		Attachments:  []AttachmentPreview{},
		MessageBytes: len(raw),
	}
	if b.From.Name != "" {
		p.From = b.From.Name + " <" + b.From.Address + ">"
	}
	for _, f := range files {
		p.Attachments = append(p.Attachments, f.AttachmentPreview)
	}
	return &Message{From: b.From.Address, Recipients: recipients, Raw: raw, Preview: p}, nil
}

func (b Builder) recipients(d Draft) ([]string, error) {
	var all []string
	seen := map[string]bool{}
	for _, field := range []struct {
		name  string
		addrs []string
	}{{"to", d.To}, {"cc", d.Cc}, {"bcc", d.Bcc}} {
		for i, addr := range field.addrs {
			if err := ValidateAddress(addr); err != nil {
				return nil, fmt.Errorf("%s[%d]: %w", field.name, i, err)
			}
			key := strings.ToLower(addr)
			if seen[key] {
				return nil, fmt.Errorf("%s[%d]: this recipient is listed more than once", field.name, i)
			}
			seen[key] = true
			all = append(all, addr)
		}
	}
	if len(all) == 0 {
		return nil, errors.New("at least one recipient is required")
	}
	if len(all) > b.MaxRecipients {
		return nil, fmt.Errorf("there are %d recipients; at most %d are allowed", len(all), b.MaxRecipients)
	}
	return all, nil
}

func decodeAttachment(a Attachment) (file, error) {
	if err := validateFilename(a.Filename); err != nil {
		return file{}, fmt.Errorf("filename: %w", err)
	}
	contentType, err := normalizeContentType(a.ContentType)
	if err != nil {
		return file{}, fmt.Errorf("content_type: %w", err)
	}
	data, err := base64.StdEncoding.DecodeString(a.ContentBase64)
	if err != nil {
		return file{}, errors.New("content_base64: is not valid standard base64")
	}
	sum := sha256.Sum256(data)
	return file{AttachmentPreview{a.Filename, contentType, len(data), hex.EncodeToString(sum[:])}, data}, nil
}

func normalizeContentType(s string) (string, error) {
	if s == "" {
		return "application/octet-stream", nil
	}
	invalid := errors.New("must be a type such as application/pdf")
	if len(s) > 200 || ValidateHeaderText(s) != nil {
		return "", invalid
	}
	mt, params, err := mime.ParseMediaType(s)
	if err != nil || strings.Count(mt, "/") != 1 {
		return "", invalid
	}
	if strings.HasPrefix(mt, "multipart/") || strings.HasPrefix(mt, "message/") {
		return "", errors.New("multipart and message types cannot be attached")
	}
	if _, ok := params["name"]; ok {
		return "", errors.New("must not have a name parameter; use filename")
	}
	out := mime.FormatMediaType(mt, params)
	if out == "" {
		return "", invalid
	}
	return out, nil
}

func (b Builder) encode(d Draft, subject, text, html string, files []file) ([]byte, error) {
	var buf bytes.Buffer
	_, domain, _ := strings.Cut(b.From.Address, "@")
	header := func(name, value string) { fmt.Fprintf(&buf, "%s: %s\r\n", name, value) }
	header("Date", b.Now().UTC().Format(time.RFC1123Z))
	header("Message-ID", "<"+rand.Text()+"@"+domain+">")
	header("From", b.From.String())
	if len(d.To) > 0 {
		header("To", strings.Join(d.To, ",\r\n "))
	}
	if len(d.Cc) > 0 {
		header("Cc", strings.Join(d.Cc, ",\r\n "))
	}
	// Bcc is left out on purpose: those recipients are only in the envelope.
	header("Subject", encodeHeader(subject))
	header("MIME-Version", "1.0")

	// The top level is a part like any other, written after the headers above.
	root := func(h textproto.MIMEHeader) (io.Writer, error) {
		for _, name := range []string{"Content-Type", "Content-Transfer-Encoding"} {
			if v := h.Get(name); v != "" {
				header(name, v)
			}
		}
		buf.WriteString("\r\n")
		return &buf, nil
	}
	var err error
	if len(files) == 0 {
		err = writeContent(root, text, html)
	} else {
		err = writeMultipart(root, "multipart/mixed", func(create createPart) error {
			if err := writeContent(create, text, html); err != nil {
				return err
			}
			for _, f := range files {
				if err := writeFile(create, f); err != nil {
					return err
				}
			}
			return nil
		})
	}
	if err != nil {
		return nil, err
	}
	if !bytes.HasSuffix(buf.Bytes(), []byte("\r\n")) {
		buf.WriteString("\r\n")
	}
	return buf.Bytes(), nil
}

type createPart func(textproto.MIMEHeader) (io.Writer, error)

func writeMultipart(create createPart, contentType string, parts func(createPart) error) error {
	boundary := rand.Text()
	w, err := create(textproto.MIMEHeader{
		"Content-Type": {mime.FormatMediaType(contentType, map[string]string{"boundary": boundary})},
	})
	if err != nil {
		return err
	}
	mw := multipart.NewWriter(w)
	if err := mw.SetBoundary(boundary); err != nil {
		return err
	}
	if err := parts(mw.CreatePart); err != nil {
		return err
	}
	return mw.Close()
}

func writeContent(create createPart, text, html string) error {
	if html == "" {
		return writeText(create, "text/plain", text)
	}
	return writeMultipart(create, "multipart/alternative", func(create createPart) error {
		if err := writeText(create, "text/plain", text); err != nil {
			return err
		}
		return writeText(create, "text/html", html)
	})
}

func writeText(create createPart, contentType, s string) error {
	w, err := create(textproto.MIMEHeader{
		"Content-Type":              {contentType + "; charset=utf-8"},
		"Content-Transfer-Encoding": {"quoted-printable"},
	})
	if err != nil {
		return err
	}
	qp := quotedprintable.NewWriter(w)
	if _, err := io.WriteString(qp, s); err != nil {
		return err
	}
	return qp.Close()
}

func writeFile(create createPart, f file) error {
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": f.Filename})
	if disposition == "" {
		return errors.New("an attachment's file name cannot be encoded")
	}
	w, err := create(textproto.MIMEHeader{
		"Content-Type":              {f.ContentType},
		"Content-Disposition":       {disposition},
		"Content-Transfer-Encoding": {"base64"},
	})
	if err != nil {
		return err
	}
	const lineBytes = 57 // 76 characters once encoded
	for data := f.data; len(data) > 0; {
		n := min(lineBytes, len(data))
		if _, err := io.WriteString(w, base64.StdEncoding.EncodeToString(data[:n])+"\r\n"); err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

// encodeHeader returns s as is when it is plain ASCII, and as folded RFC 2047
// words otherwise. Text that merely looks like an encoded word is encoded too,
// so that the reader sees what the preview showed.
func encodeHeader(s string) string {
	plain := !strings.Contains(s, "=?")
	for i := 0; i < len(s) && plain; i++ {
		plain = s[i] < utf8.RuneSelf
	}
	if plain {
		return s
	}
	const wordBytes = 45 // 72 characters once encoded, under the limit of 75
	var words []string
	word := ""
	for _, r := range s {
		if len(word)+utf8.RuneLen(r) > wordBytes {
			words, word = append(words, word), ""
		}
		word += string(r)
	}
	words = append(words, word)
	for i, w := range words {
		words[i] = "=?utf-8?b?" + base64.StdEncoding.EncodeToString([]byte(w)) + "?="
	}
	return strings.Join(words, "\r\n ")
}

func unixLines(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}
