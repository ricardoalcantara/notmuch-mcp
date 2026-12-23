package nm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ErrNotFound means the thread or message does not exist.
var ErrNotFound = errors.New("notmuch: not found")

// Message is one message from `notmuch show --format=json`.
type Message struct {
	ID        string            `json:"id"`
	Timestamp int64             `json:"timestamp"`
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
	for _, m := range msgs {
		if m.ID == msgID {
			return m, nil
		}
	}
	return nil, ErrNotFound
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
