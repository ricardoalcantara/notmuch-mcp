// Package hosttest is a fake of what runs on the host: it waits for a request,
// takes it, "synchronizes" and writes the status, like the systemd units of
// notmuch-more.
package hosttest

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Host is a fake host for the folder Dir.
type Host struct {
	T      testing.TB
	Dir    string
	Takes  time.Duration // how long a sync takes
	Result string        // of the next syncs
	Silent bool          // take the requests, but never write the status

	Syncs atomic.Int32 // how many have started
}

// Serve answers requests until stop is closed.
func (h *Host) Serve(stop <-chan struct{}) {
	for {
		if _, err := os.Lstat(h.path("request")); err == nil {
			h.Sync()
			continue // systemd looks again as soon as the service ends
		}
		select {
		case <-stop:
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// Sync runs once, as the timer of the host does too.
func (h *Host) Sync() {
	h.Syncs.Add(1)
	if err := os.RemoveAll(h.path("request")); err != nil {
		h.T.Error(err)
	}
	old := h.status()
	h.Write(time.Now().Unix(), old["finished"], old["result"])
	time.Sleep(h.Takes)
	h.Write(h.status()["started"], time.Now().Unix(), h.Result)
}

// Write replaces the status in one step.
func (h *Host) Write(started, finished, result any) {
	if h.Silent {
		return
	}
	h.WriteRaw(fmt.Sprintf("started=%v\nfinished=%v\nresult=%v\n", started, finished, result))
}

// WriteRaw replaces the status with any content.
func (h *Host) WriteRaw(content string) {
	tmp := h.path(".status.tmp")
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		h.T.Error(err)
	}
	if err := os.Rename(tmp, h.path("status")); err != nil {
		h.T.Error(err)
	}
}

func (h *Host) status() map[string]string {
	data, _ := os.ReadFile(h.path("status"))
	kv := map[string]string{}
	for line := range strings.Lines(string(data)) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		kv[k] = v
	}
	return kv
}

func (h *Host) path(name string) string { return filepath.Join(h.Dir, name) }
