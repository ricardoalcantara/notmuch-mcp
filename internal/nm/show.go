package nm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ErrNotFound means the thread or message does not exist.
var ErrNotFound = errors.New("notmuch: not found")

// Message is one message from `notmuch show --format=json`.
type Message struct {
	ID        string            `json:"id"`
	Timestamp int64             `json:"timestamp"`
	Files     []string          `json:"filename"`
	Headers   map[string]string `json:"headers"`
	Body      []Part            `json:"body"`
}

// Part is one MIME part. Content is a string for text parts, an array of
// parts for multipart/*, an array of {headers, body} for message/rfc822, and
// absent for other parts.
type Part struct {
	ID          int             `json:"id"`
	ContentType string          `json:"content-type"`
	Content     json.RawMessage `json:"content"`
	Disposition string          `json:"content-disposition"`
	ContentID   string          `json:"content-id"`
	Filename    string          `json:"filename"`
	Encoding    string          `json:"content-transfer-encoding"`
	Length      int64           `json:"content-length"` // encoded size, as notmuch reports it
}

// Text returns the decoded (UTF-8) content of a text part.
func (p Part) Text() (string, bool) {
	if len(p.Content) == 0 || p.Content[0] != '"' {
		return "", false
	}
	var s string
	if err := json.Unmarshal(p.Content, &s); err != nil {
		return "", false
	}
	return s, true
}

// Children returns the sub-parts of a multipart part.
func (p Part) Children() []Part {
	if !strings.HasPrefix(strings.ToLower(p.ContentType), "multipart/") || len(p.Content) == 0 || p.Content[0] != '[' {
		return nil
	}
	var kids []Part
	if err := json.Unmarshal(p.Content, &kids); err != nil {
		return nil
	}
	return kids
}

// MessageIDs lists the messages of a thread, oldest first. It needs only the
// index, so it works while message files are being moved.
func (c *Client) MessageIDs(ctx context.Context, tid string) ([]string, error) {
	if !ValidThreadID(tid) {
		return nil, ErrNotFound
	}
	// Tags that the configuration hides from searches must not hide part of a
	// thread that was asked for by its id.
	out, err := c.R.Run(ctx, Args("search", []string{"--format=json", "--output=messages", "--sort=oldest-first", "--exclude=false"}, "thread:"+tid))
	if err != nil {
		return nil, err
	}
	var ids []string
	if err := json.Unmarshal(out, &ids); err != nil {
		return nil, fmt.Errorf("notmuch search: bad JSON: %w", err)
	}
	if len(ids) == 0 {
		return nil, ErrNotFound
	}
	return ids, nil
}

// ShowMessage returns one message by its id, with the content of its text parts.
func (c *Client) ShowMessage(ctx context.Context, msgID string) (*Message, error) {
	if !ValidMsgID(msgID) {
		return nil, ErrNotFound
	}
	opts := []string{"--format=json", "--entire-thread=false", "--exclude=false", "--decrypt=false", "--include-html=true"}
	out, err := c.R.Run(ctx, Args("show", opts, QuoteTerm("id", msgID)))
	if err != nil {
		return nil, err
	}
	msgs, err := messages(out)
	if err != nil {
		return nil, err
	}
	for _, m := range msgs {
		if m.ID == msgID {
			return m, nil
		}
	}
	return nil, ErrNotFound
}

// Files lists the files of a message: one for each copy of it, and also one for
// each different message that has the same id.
func (c *Client) Files(ctx context.Context, msgID string) ([]string, error) {
	if !ValidMsgID(msgID) {
		return nil, ErrNotFound
	}
	out, err := c.R.Run(ctx, Args("search", []string{"--format=json", "--output=files", "--exclude=false"}, QuoteTerm("id", msgID)))
	if err != nil {
		return nil, err
	}
	var files []string
	if err := json.Unmarshal(out, &files); err != nil {
		return nil, fmt.Errorf("notmuch search: bad JSON: %w", err)
	}
	if len(files) == 0 {
		return nil, ErrNotFound
	}
	return files, nil
}

// Matching lists the messages that match a query, and not their whole threads,
// from the newest to the oldest. Unlike a search, it needs a query.
func (c *Client) Matching(ctx context.Context, q string) ([]string, error) {
	if strings.TrimSpace(q) == "" {
		return nil, fmt.Errorf("%w: it is empty", ErrBadQuery)
	}
	q, err := NormalizeQuery(q)
	if err != nil {
		return nil, err
	}
	out, err := c.R.Run(ctx, Args("search", []string{"--format=json", "--output=messages", "--sort=newest-first"}, q))
	if err != nil {
		return nil, err
	}
	var ids []string
	if err := json.Unmarshal(out, &ids); err != nil {
		return nil, fmt.Errorf("notmuch search: bad JSON: %w", err)
	}
	return ids, nil
}

// Summary is what the index knows about a message.
type Summary struct {
	Files   []string          // as in Client.Files
	Headers map[string]string // decoded, of one of the files; nil if it is gone
}

const (
	maxSummaries = 200
	// The system limits one argument to 128 KiB.
	maxSummaryQuery = 100_000
)

// Summaries returns the files and the headers of many messages at once. The
// ones that the index does not have, or whose id is not valid, are left out.
func (c *Client) Summaries(ctx context.Context, ids []string) (map[string]Summary, error) {
	out := make(map[string]Summary, len(ids))
	ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return !ValidMsgID(id) })
	for len(ids) > 0 {
		n, size := 0, 0
		for n < len(ids) && n < maxSummaries {
			if size += len(QuoteTerm("id", ids[n])) + len(" or "); n > 0 && size > maxSummaryQuery {
				break
			}
			n++
		}
		if err := c.summarize(ctx, ids[:n], out); err != nil {
			return nil, err
		}
		ids = ids[n:]
	}
	return out, nil
}

func (c *Client) summarize(ctx context.Context, ids []string, out map[string]Summary) error {
	terms := make([]string, len(ids))
	for i, id := range ids {
		terms[i] = QuoteTerm("id", id)
	}
	printed, err := c.R.Run(ctx, Args("show", []string{"--format=json", "--body=false", "--entire-thread=false", "--exclude=false", "--decrypt=false"},
		strings.Join(terms, " or ")))
	if errors.Is(err, ErrFileGone) {
		// One missing file spoils the answer about all of them. Halves find it.
		if len(ids) > 1 {
			half := len(ids) / 2
			if err := c.summarize(ctx, ids[:half], out); err != nil {
				return err
			}
			return c.summarize(ctx, ids[half:], out)
		}
		files, err := c.Files(ctx, ids[0])
		if err == nil {
			out[ids[0]] = Summary{Files: files}
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		return nil
	} else if err != nil {
		return err
	}
	msgs, err := messages(printed)
	if err != nil {
		return err
	}
	for _, m := range msgs {
		if len(m.Files) == 0 {
			return fmt.Errorf("notmuch show: message without a file")
		}
		out[m.ID] = Summary{m.Files, m.Headers}
	}
	return nil
}

// copyArgs selects one of the Files of a message, counting from 1.
func copyArgs(msgID, format string, number int) []string {
	return Args("show", []string{"--format=" + format, "--entire-thread=false", "--exclude=false", "--decrypt=false",
		fmt.Sprintf("--duplicate=%d", number)}, QuoteTerm("id", msgID))
}

// CopyHeaders returns the decoded headers of one of the Files of a message.
func (c *Client) CopyHeaders(ctx context.Context, msgID string, number int) (map[string]string, error) {
	out, err := c.R.Run(ctx, slices.Insert(copyArgs(msgID, "json", number), 1, "--body=false"))
	if err != nil {
		return nil, err
	}
	// With --duplicate, notmuch prints the message alone, without its thread.
	var m Message
	if err := json.Unmarshal(out, &m); err != nil {
		return nil, fmt.Errorf("notmuch show: bad JSON: %w", err)
	}
	if m.ID != msgID {
		return nil, ErrNotFound
	}
	return m.Headers, nil
}

// RawHeader returns the header of one of the Files of a message, as written.
func (c *Client) RawHeader(ctx context.Context, msgID string, number int) ([]byte, error) {
	out, err := c.R.Run(ctx, copyArgs(msgID, "raw", number))
	if err != nil {
		return nil, err
	}
	end := len(out)
	for _, blank := range []string{"\n\n", "\n\r\n"} {
		if i := bytes.Index(out[:end], []byte(blank)); i >= 0 {
			end = i + 1
		}
	}
	return bytes.Clone(out[:end]), nil
}

// messages reads the output of show.
func messages(out []byte) ([]*Message, error) {
	var threads []json.RawMessage
	if err := json.Unmarshal(out, &threads); err != nil {
		return nil, fmt.Errorf("notmuch show: bad JSON: %w", err)
	}
	var msgs []*Message
	for _, th := range threads {
		if err := flatten(th, &msgs); err != nil {
			return nil, err
		}
	}
	return msgs, nil
}

// flatten walks a notmuch thread tree: a list of [message, [replies...]] pairs.
func flatten(raw json.RawMessage, out *[]*Message) error {
	var pairs [][]json.RawMessage
	if err := json.Unmarshal(raw, &pairs); err != nil {
		return fmt.Errorf("notmuch show: bad thread JSON: %w", err)
	}
	for _, pair := range pairs {
		if len(pair) != 2 {
			return fmt.Errorf("notmuch show: bad thread node")
		}
		if string(pair[0]) != "null" {
			m := new(Message)
			if err := json.Unmarshal(pair[0], m); err != nil {
				return fmt.Errorf("notmuch show: bad message JSON: %w", err)
			}
			*out = append(*out, m)
		}
		if err := flatten(pair[1], out); err != nil {
			return err
		}
	}
	return nil
}
