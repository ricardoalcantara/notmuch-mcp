package message

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"strings"
	"testing"
	"time"
)

func builder() Builder {
	return Builder{
		From:          mail.Address{Name: "Example Sender", Address: "sender@example.com"},
		MaxBytes:      1 << 20,
		MaxRecipients: 5,
		Now:           func() time.Time { return time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC) },
	}
}

func valid() Draft {
	return Draft{To: []string{"to@example.com"}, Subject: "Hello", Text: "Hi"}
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

type leaf struct {
	header map[string][]string
	body   []byte
}

// leaves reads a message the way a mail client would.
func leaves(t *testing.T, header map[string][]string, body io.Reader) []leaf {
	t.Helper()
	h := mail.Header(header)
	mt, params, err := mime.ParseMediaType(h.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(mt, "multipart/") {
		var out []leaf
		mr := multipart.NewReader(body, params["boundary"])
		for {
			p, err := mr.NextRawPart()
			if err == io.EOF {
				return out
			}
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, leaves(t, p.Header, p)...)
		}
	}
	switch h.Get("Content-Transfer-Encoding") {
	case "quoted-printable":
		body = quotedprintable.NewReader(body)
	case "base64":
		body = base64.NewDecoder(base64.StdEncoding, body)
	default:
		t.Fatalf("encoding %q", h.Get("Content-Transfer-Encoding"))
	}
	data, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	return []leaf{{header, data}}
}

func parse(t *testing.T, raw []byte) (*mail.Message, []leaf) {
	t.Helper()
	m, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	return m, leaves(t, m.Header, m.Body)
}

func decodeHeader(t *testing.T, s string) string {
	t.Helper()
	out, err := new(mime.WordDecoder).DecodeHeader(s)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestMessageMatchesPreview(t *testing.T) {
	subject := strings.Repeat("Relatório de vendas 📈 ", 12) + "fim"
	d := Draft{
		To:      []string{"to@example.com", "to2@example.com"},
		Cc:      []string{"cc@example.com"},
		Bcc:     []string{"hidden@example.com"},
		Subject: subject,
		Text:    "Olá\n.\n.. linha com ponto\ntrailing space \n" + strings.Repeat("x", 3000),
		HTML:    "<p>Olá = mundo</p>\n",
		Attachments: []Attachment{
			{Filename: `relatório "final".csv`, ContentType: "text/csv; charset=utf-8", ContentBase64: b64("a,b\r\n1,2\n")},
			{Filename: "blob.bin", ContentBase64: b64("\x00\x01\xff")},
		},
	}
	m, err := builder().Build(d)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(m.Recipients, ","); got != "to@example.com,to2@example.com,cc@example.com,hidden@example.com" {
		t.Errorf("envelope = %s", got)
	}
	parsed, parts := parse(t, m.Raw)
	if got := decodeHeader(t, parsed.Header.Get("Subject")); got != m.Preview.Subject || got != subject {
		t.Errorf("subject = %q", got)
	}
	if got := parsed.Header.Get("To"); got != "to@example.com, to2@example.com" {
		t.Errorf("to = %q", got)
	}
	if got := parsed.Header.Get("Cc"); got != "cc@example.com" {
		t.Errorf("cc = %q", got)
	}
	from, err := parsed.Header.AddressList("From")
	if err != nil || from[0].Name != "Example Sender" || from[0].Address != "sender@example.com" {
		t.Errorf("from = %v, %v", from, err)
	}
	if date, err := parsed.Header.Date(); err != nil || date.Year() != 2030 {
		t.Errorf("date = %v, %v", date, err)
	}
	if !strings.HasSuffix(parsed.Header.Get("Message-Id"), "@example.com>") {
		t.Errorf("message id = %q", parsed.Header.Get("Message-Id"))
	}

	if len(parts) != 4 {
		t.Fatalf("%d parts", len(parts))
	}
	unixText := strings.ReplaceAll(string(parts[0].body), "\r\n", "\n")
	if unixText != d.Text || m.Preview.Text != d.Text {
		t.Errorf("text differs from the preview")
	}
	if got := strings.ReplaceAll(string(parts[1].body), "\r\n", "\n"); got != d.HTML || m.Preview.HTML != d.HTML {
		t.Errorf("html = %q", got)
	}
	for i, a := range m.Preview.Attachments {
		p := parts[i+2]
		_, params, err := mime.ParseMediaType(mail.Header(p.header).Get("Content-Disposition"))
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(p.body)
		if params["filename"] != a.Filename || a.Filename != d.Attachments[i].Filename ||
			mail.Header(p.header).Get("Content-Type") != a.ContentType ||
			a.SizeBytes != len(p.body) || a.SHA256 != hex.EncodeToString(sum[:]) {
			t.Errorf("attachment %d: %+v, headers %v", i, a, p.header)
		}
	}
	if m.Preview.Attachments[1].ContentType != "application/octet-stream" {
		t.Errorf("default type = %s", m.Preview.Attachments[1].ContentType)
	}
	if m.Preview.MessageBytes != len(m.Raw) {
		t.Error("wrong size in the preview")
	}
}

func TestWireFormat(t *testing.T) {
	d := valid()
	d.Subject = strings.Repeat("ação ", 80) + "."
	d.Text = strings.Repeat("palavra ", 500) + "\r\nCR alone\rend"
	d.Attachments = []Attachment{{Filename: strings.Repeat("é", 100) + ".txt", ContentBase64: b64(strings.Repeat("z", 5000))}}
	m, err := builder().Build(d)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(m.Raw, []byte("\r\n")) {
		t.Error("message does not end in CRLF")
	}
	stripped := bytes.ReplaceAll(m.Raw, []byte("\r\n"), nil)
	if bytes.ContainsAny(stripped, "\r\n") {
		t.Error("bare CR or LF in the message")
	}
	for _, line := range bytes.Split(m.Raw, []byte("\r\n")) {
		if len(line) > 998 {
			t.Errorf("line of %d bytes", len(line))
		}
	}
	for _, b := range m.Raw {
		if b >= 0x80 {
			t.Fatal("message is not pure ASCII")
		}
	}
	_, parts := parse(t, m.Raw)
	if got := strings.ReplaceAll(string(parts[0].body), "\r\n", "\n"); got != m.Preview.Text || !strings.HasSuffix(got, "\nCR alone\nend") {
		t.Error("line endings differ between preview and message")
	}
}

func TestBccNeverInHeaders(t *testing.T) {
	d := valid()
	d.Bcc = []string{"hidden@example.com"}
	m, err := builder().Build(d)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(m.Raw, []byte("hidden@")) || bytes.Contains(bytes.ToLower(m.Raw), []byte("bcc:")) {
		t.Error("the message reveals the bcc recipient")
	}
	if len(m.Preview.Bcc) != 1 {
		t.Error("the preview hides the bcc recipient")
	}
}

// A subject that looks already encoded would reach the reader decoded, so
// they would see something other than the preview.
func TestSubjectLooksEncoded(t *testing.T) {
	d := valid()
	d.Subject = "=?utf-8?q?Something_else?="
	m, err := builder().Build(d)
	if err != nil {
		t.Fatal(err)
	}
	parsed, _ := parse(t, m.Raw)
	if got := decodeHeader(t, parsed.Header.Get("Subject")); got != d.Subject {
		t.Errorf("reader sees %q", got)
	}
}

// What people really write must pass, although it is made of characters that
// are not visible by themselves.
func TestAcceptsEmojiAndRightToLeftText(t *testing.T) {
	for _, s := range []string{
		"\U0001F468\u200D\U0001F469\u200D\U0001F467 \u2764\uFE0F \U0001F44D\U0001F3FD \U0001F1E7\U0001F1F7", // family, heart, skin tone, flag
		"\U0001F3F4\U000E0067\U000E0062\U000E0065\U000E006E\U000E0067\U000E007F",                            // flags of England,
		"\U0001F3F4\U000E0067\U000E0062\U000E0073\U000E0063\U000E0074\U000E007F",                            // Scotland
		"\U0001F3F4\U000E0067\U000E0062\U000E0077\U000E006C\U000E0073\U000E007F",                            // and Wales
		"\u05E9\u05DC\u05D5\u05DD (ABC)\u200F, \u0645\u0631\u062D\u0628\u0627 123\u200E",                    // Hebrew and Arabic with their marks
		"\u0645\u06CC\u200C\u062E\u0648\u0627\u0647\u0645",                                                  // Persian with a non-joiner
	} {
		d := valid()
		d.Subject, d.Text, d.HTML = s, s, "<p>"+s+"</p>"
		d.Attachments = []Attachment{{Filename: s + ".txt", ContentBase64: "YQ=="}}
		m, err := builder().Build(d)
		if err != nil {
			t.Errorf("%q: %v", s, err)
		} else if m.Preview.Text != s || m.Preview.Subject != s {
			t.Errorf("%q changed to %q", s, m.Preview.Text)
		}
	}
}

func TestRejects(t *testing.T) {
	att := func(a Attachment) func(*Draft) { return func(d *Draft) { d.Attachments = []Attachment{a} } }
	cases := map[string]struct {
		change func(*Draft)
		want   string
	}{
		"subject CRLF injection":     {func(d *Draft) { d.Subject = "Hi\r\nBcc: x@example.com" }, "subject"},
		"subject LF injection":       {func(d *Draft) { d.Subject = "Hi\nBcc: x@example.com" }, "subject"},
		"subject CR injection":       {func(d *Draft) { d.Subject = "Hi\rBcc: x@example.com" }, "subject"},
		"subject unicode newline":    {func(d *Draft) { d.Subject = "Hi\u2028Bcc: x@example.com" }, "subject"},
		"subject NUL":                {func(d *Draft) { d.Subject = "Hi\x00" }, "subject"},
		"subject bidi override":      {func(d *Draft) { d.Subject = "Hi \u202Eevil" }, "subject"},
		"subject invisible ASCII":    {func(d *Draft) { d.Subject = "Hi\U000E0070\U000E0077" }, "subject"},
		"subject invalid UTF-8":      {func(d *Draft) { d.Subject = "Hi \xff" }, "subject"},
		"subject empty":              {func(d *Draft) { d.Subject = "  " }, "subject"},
		"subject too long":           {func(d *Draft) { d.Subject = strings.Repeat("a", 501) }, "subject"},
		"to CRLF injection":          {func(d *Draft) { d.To = []string{"a@example.com\r\nBcc: x@example.com"} }, "to[0]"},
		"cc CRLF injection":          {func(d *Draft) { d.Cc = []string{"a@example.com\r\nDATA"} }, "cc[0]"},
		"bcc command injection":      {func(d *Draft) { d.Bcc = []string{"a@example.com>\r\nRCPT TO:<x@example.com"} }, "bcc[0]"},
		"address closes the bracket": {func(d *Draft) { d.To = []string{"a@example.com> SIZE=1"} }, "to[0]"},
		"two addresses in one":       {func(d *Draft) { d.To = []string{"a@example.com, b@example.com"} }, "to[0]"},
		"display name":               {func(d *Draft) { d.To = []string{"A <a@example.com>"} }, "to[0]"},
		"non-ASCII address":          {func(d *Draft) { d.To = []string{"joão@example.com"} }, "to[0]"},
		"no at sign":                 {func(d *Draft) { d.To = []string{"example.com"} }, "to[0]"},
		"dot at the end":             {func(d *Draft) { d.To = []string{"a.@example.com"} }, "to[0]"},
		"empty domain label":         {func(d *Draft) { d.To = []string{"a@example..com"} }, "to[0]"},
		"same recipient twice":       {func(d *Draft) { d.Bcc = []string{"TO@example.com"} }, "bcc[0]"},
		"no recipients":              {func(d *Draft) { d.To = nil }, "recipient"},
		"too many recipients": {func(d *Draft) {
			d.Cc = []string{"1@example.com", "2@example.com", "3@example.com"}
			d.Bcc = []string{"4@example.com", "5@example.com"}
		}, "at most 5"},
		"no text":                        {func(d *Draft) { d.Text = "" }, "text"},
		"NUL in the text":                {func(d *Draft) { d.Text = "a\x00b" }, "text"},
		"escape code in the HTML":        {func(d *Draft) { d.HTML = "a\x1b[2J" }, "html"},
		"direction override in the text": {func(d *Draft) { d.Text = "a \u202Eb" }, "text"},
		"direction isolate in the text":  {func(d *Draft) { d.Text = "a \u2066b" }, "text"},
		"direction override in the HTML": {func(d *Draft) { d.HTML = "a \u202Db" }, "html"},
		"invisible ASCII in the text":    {func(d *Draft) { d.Text = "a\U000E0070\U000E0077" }, "text"},
		"invisible ASCII in the HTML":    {func(d *Draft) { d.HTML = "a\U000E0001" }, "html"},
		"invisible ASCII after a flag":   {func(d *Draft) { d.Text = "\U0001F3F4\U000E0070\U000E0077\U000E007F" }, "text"},
		"file name invisible ASCII":      {att(Attachment{Filename: "a\U000E0070.txt", ContentBase64: "YQ=="}), "attachments[0]"},
		"file name injection":            {att(Attachment{Filename: "a\r\nX: y", ContentBase64: "YQ=="}), "attachments[0]"},
		"file name with a path":          {att(Attachment{Filename: "../a", ContentBase64: "YQ=="}), "attachments[0]"},
		"file name with backslash":       {att(Attachment{Filename: `c:\a`, ContentBase64: "YQ=="}), "attachments[0]"},
		"file name bidi override":        {att(Attachment{Filename: "a\u202Efdp.exe", ContentBase64: "YQ=="}), "attachments[0]"},
		"file name encoded word":         {att(Attachment{Filename: "=?utf-8?q?evil=2Eexe?=.txt", ContentBase64: "YQ=="}), "attachments[0]"},
		"no file name":                   {att(Attachment{ContentBase64: "YQ=="}), "attachments[0]"},
		"long file name":                 {att(Attachment{Filename: strings.Repeat("a", 256), ContentBase64: "YQ=="}), "attachments[0]"},
		"type injection":                 {att(Attachment{Filename: "a", ContentType: "text/plain\r\nX: y", ContentBase64: "YQ=="}), "attachments[0]"},
		"type without subtype":           {att(Attachment{Filename: "a", ContentType: "text", ContentBase64: "YQ=="}), "attachments[0]"},
		"type is multipart":              {att(Attachment{Filename: "a", ContentType: "multipart/mixed; boundary=x", ContentBase64: "YQ=="}), "attachments[0]"},
		"type is a message":              {att(Attachment{Filename: "a", ContentType: "message/rfc822", ContentBase64: "YQ=="}), "attachments[0]"},
		"type renames the file":          {att(Attachment{Filename: "a", ContentType: "text/plain; name=b.exe", ContentBase64: "YQ=="}), "attachments[0]"},
		"bad base64":                     {att(Attachment{Filename: "a", ContentBase64: "not base64!"}), "attachments[0]"},
		"message too large":              {att(Attachment{Filename: "a", ContentBase64: b64(strings.Repeat("a", 1<<20))}), "limit"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := valid()
			tc.change(&d)
			_, err := builder().Build(d)
			if err == nil {
				t.Fatal("accepted")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}
