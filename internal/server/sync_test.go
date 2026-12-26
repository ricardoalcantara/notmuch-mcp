package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ricardoalcantara/notmuch-mcp/internal/config"
	"github.com/ricardoalcantara/notmuch-mcp/internal/hosttest"
	"github.com/ricardoalcantara/notmuch-mcp/internal/mailsync"
)

// startSync returns a server with a shared folder. If result is not empty, a
// host synchronizes with that result.
func startSync(t *testing.T, result string) (*fixture, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "sentinel-folder")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f := startReading(t, script(t, "exit 1"), func(c *config.Config) { c.SyncDir = dir })
	if result != "" {
		h := &hosttest.Host{T: t, Dir: dir, Takes: 1100 * time.Millisecond, Result: result}
		stop, done := make(chan struct{}), make(chan struct{})
		go func() { defer close(done); h.Serve(stop) }()
		t.Cleanup(func() { close(stop); <-done })
	}
	return f, dir
}

func TestSyncMail(t *testing.T) {
	t.Parallel()
	for result, want := range map[string]struct {
		first, second string
		isErr         bool
	}{
		"success":   {"synced", "already_synced", false},
		"exit-code": {"failed", "failed", true},
	} {
		t.Run(result, func(t *testing.T) {
			t.Parallel()
			f, _ := startSync(t, result)
			cs := f.connect(t)
			var first, second syncOutput
			before := time.Now().Truncate(time.Second)
			text, isErr := call(t, cs, "sync_mail", nil)
			if err := json.Unmarshal([]byte(text), &first); err != nil || isErr != want.isErr || first.Status != want.first {
				t.Fatalf("%v %s", isErr, text)
			}
			started, err1 := time.Parse(time.RFC3339, first.StartedAt)
			finished, err2 := time.Parse(time.RFC3339, first.FinishedAt)
			if err := errors.Join(err1, err2); err != nil || started.Before(before) || !finished.After(started) || finished.After(time.Now()) {
				t.Errorf("%s", text)
			}
			text, isErr = call(t, cs, "sync_mail", map[string]any{})
			if err := json.Unmarshal([]byte(text), &second); err != nil || isErr != want.isErr || second.Status != want.second ||
				second.StartedAt != first.StartedAt || second.FinishedAt != first.FinishedAt || !strings.Contains(second.Detail, "less than a minute ago") {
				t.Errorf("%v %s", isErr, text)
			}
			logs := f.logs.String()
			if !strings.Contains(logs, `"sync finished","status":"`+want.first+`"`) || strings.Contains(logs, "sentinel") {
				t.Errorf("log:\n%s", logs)
			}
		})
	}
}

func TestSyncTool(t *testing.T) {
	t.Parallel()
	f, dir := startSync(t, "")
	cs := f.connect(t)
	r, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range r.Tools {
		if tool.Name != "sync_mail" {
			continue
		}
		schema, _ := json.Marshal(tool.InputSchema)
		var in struct{ Properties map[string]any }
		if err := json.Unmarshal(schema, &in); err != nil || len(in.Properties) != 0 {
			t.Errorf("it takes arguments: %s", schema)
		}
		if a := tool.Annotations; a.ReadOnlyHint || *a.DestructiveHint || !*a.OpenWorldHint {
			t.Errorf("%+v", a)
		}
		for _, want := range []string{"does not send, move or delete", "no confirmation", "recent email that search_email did not find", "not use it before every search"} {
			if !strings.Contains(tool.Description, want) {
				t.Errorf("the description has no %q", want)
			}
		}
	}
	// The agent chooses nothing.
	if r, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "sync_mail", Arguments: map[string]any{"account": "x"}}); err == nil && !r.IsError {
		t.Errorf("an argument was accepted: %+v", r)
	}
	if list, _ := os.ReadDir(dir); len(list) != 0 {
		t.Errorf("files: %v", list)
	}
}

func TestClientDisconnectsWhileSyncing(t *testing.T) {
	t.Parallel()
	f, dir := startSync(t, "")
	cs := f.connect(t)
	requested := func() bool { _, err := os.Lstat(filepath.Join(dir, "request")); return err == nil }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		cs.CallTool(ctx, &mcp.CallToolParams{Name: "sync_mail"})
	}()
	waitFor(t, requested)
	cancel()
	<-done
	waitFor(t, func() bool { return strings.Contains(f.logs.String(), "sync wait cancelled") })
	if !requested() {
		t.Error("the request is gone")
	}
}

// Cutting the connection, without the notice that a client sends when it cancels.
func TestConnectionLostWhileSyncing(t *testing.T) {
	t.Parallel()
	f, dir := startSync(t, "")
	cs := f.connect(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "sync_mail"})
	}()
	waitFor(t, func() bool { _, err := os.Lstat(filepath.Join(dir, "request")); return err == nil })
	f.http.CloseClientConnections()
	waitFor(t, func() bool { return strings.Contains(f.logs.String(), "sync wait cancelled") })
	<-done
}

func TestSyncStopsWithTheServer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	srv := New(&config.Config{SyncDir: dir}, "test", slog.New(slog.DiscardHandler))
	srv.StopWaiting()
	if _, _, err := srv.sync(context.Background(), nil, syncInput{}); err == nil || !strings.Contains(err.Error(), "stopping") {
		t.Errorf("%v", err)
	}
	New(&config.Config{}, "test", slog.New(slog.DiscardHandler)).StopWaiting() // nothing to stop
}

func TestSyncFolderIsGone(t *testing.T) {
	t.Parallel()
	f, dir := startSync(t, "")
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	text, isErr := call(t, f.connect(t), "sync_mail", nil)
	if !isErr || !strings.Contains(text, "no synchronization was requested") || strings.Contains(text, "sentinel") {
		t.Errorf("%v %s", isErr, text)
	}
	if logs := f.logs.String(); !strings.Contains(logs, "cannot write the request") || strings.Contains(logs, "sentinel") {
		t.Errorf("log:\n%s", logs)
	}
}

// No text may say that the email is up to date if that is not known.
func TestDescribeSync(t *testing.T) {
	seen := map[string]bool{}
	for _, r := range []mailsync.Result{
		{Outcome: mailsync.Synced}, {Outcome: mailsync.Synced, Recent: true}, {Outcome: mailsync.Failed, Word: "exit-code"},
		{Outcome: mailsync.Failed, Word: "exit-code", Recent: true}, {Outcome: mailsync.Unknown}, {Outcome: mailsync.Running},
		{Outcome: mailsync.Running, Queued: true}, {Outcome: mailsync.NoAnswer},
	} {
		text := describeSync(r)
		if text == "" || seen[text] {
			t.Errorf("%+v: %q", r, text)
		}
		seen[text] = true
		if strings.Contains(text, "was synchronized.") != (r.Outcome == mailsync.Synced) {
			t.Errorf("%+v: %q", r, text)
		}
		if strings.Contains(text, "exit-code") != (r.Outcome == mailsync.Failed) || strings.Contains(text, "less than a minute ago") != r.Recent {
			t.Errorf("%+v: %q", r, text)
		}
	}
}
