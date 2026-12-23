package nm

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

// cannedRunner returns fixed output and records the args it was called with.
type cannedRunner struct {
	out  []byte
	args [][]string
}

func (c *cannedRunner) Run(_ context.Context, args []string) ([]byte, error) {
	c.args = append(c.args, args)
	return c.out, nil
}

func golden(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseThreadNesting(t *testing.T) {
	r := &cannedRunner{out: golden(t, "thread.json")}
	m, err := NewClient(r).ShowMessage(context.Background(), "thread-2@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if m.Headers["Subject"] != "Re: Planning the trip" || m.Timestamp != 1797336000 {
		t.Errorf("msg = %+v", m)
	}
}

func TestInvalidIDsNeverReachNotmuch(t *testing.T) {
	r := &cannedRunner{out: golden(t, "thread.json")}
	c := NewClient(r)
	for _, id := range []string{"", "thread:x or *", "6d", "../../../etc/pass"} {
		if _, err := c.MessageIDs(context.Background(), id); !errors.Is(err, ErrNotFound) {
			t.Errorf("thread %q: %v", id, err)
		}
	}
	for _, id := range []string{"", "a\nb@example.com", "a\x00b", strings.Repeat("a", 999)} {
		if _, err := c.ShowMessage(context.Background(), id); !errors.Is(err, ErrNotFound) {
			t.Errorf("message %q: %v", id, err)
		}
	}
	if len(r.args) != 0 {
		t.Errorf("notmuch was called: %q", r.args)
	}
}

func TestPartTextVsChildren(t *testing.T) {
	r := &cannedRunner{out: golden(t, "attach.json")}
	m, err := NewClient(r).ShowMessage(context.Background(), "attach-1@example.com")
	if err != nil {
		t.Fatal(err)
	}
	root := m.Body[0]
	if root.ContentType != "multipart/mixed" {
		t.Fatalf("root = %+v", root)
	}
	if _, ok := root.Text(); ok {
		t.Error("multipart reported as text")
	}
	kids := root.Children()
	if len(kids) != 3 {
		t.Fatalf("children = %d", len(kids))
	}
	if s, ok := kids[0].Text(); !ok || !strings.Contains(s, "Two attachments") {
		t.Errorf("text part = %q, %v", s, ok)
	}
	if kids[1].Filename != "relatório.pdf" || kids[1].Disposition != "attachment" || kids[1].Length == 0 {
		t.Errorf("pdf part = %+v", kids[1])
	}
}

func TestShowMessageQuotesID(t *testing.T) {
	r := &cannedRunner{out: golden(t, "empty.json")}
	if _, err := NewClient(r).ShowMessage(context.Background(), `a"b@x`); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v", err)
	}
	args := r.args[0]
	if args[len(args)-1] != `id:"a""b@x"` || args[len(args)-2] != "--" {
		t.Errorf("args = %q", args)
	}
}
