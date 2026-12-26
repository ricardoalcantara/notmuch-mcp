// Package mailsync asks the host to synchronize the mail, and waits for it.
//
// It runs nothing. It shares a folder with the host, in the same way as the
// Sync button of notmuch-more, and both can use the same folder:
//
//	request  written here: requested=<unix time>. The host takes it by deleting
//	         it, and then synchronizes.
//	status   written by the host: started=<unix time>, finished=<unix time> and
//	         result=<word>, in three lines. When a sync starts, only started
//	         changes: finished and result are still those of the one before.
package mailsync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	maxWait = 2 * time.Minute
	poll    = 500 * time.Millisecond
	// minInterval is the least time between the starts of two syncs that are
	// asked for here: mail providers limit the connections.
	minInterval = time.Minute
	// A sync that started longer ago than this and has no end was interrupted.
	maxRunning = time.Hour

	maxStatusBytes = 4096
	success        = "success"
)

// ErrStopping means that the wait was given up because the server is stopping.
var ErrStopping = errors.New("the server is stopping")

// Outcome is what is known about a sync.
type Outcome string

const (
	Synced   Outcome = "synced"         // its end was seen, and it succeeded
	Failed   Outcome = "failed"         // its end was seen, and it did not succeed
	Running  Outcome = "still_running"  // its end was not seen in time
	NoAnswer Outcome = "no_answer"      // the host has not taken the request
	Unknown  Outcome = "unknown_result" // the host took the request, but did not say how it went
)

// Result says how a sync went. Times that are not known are zero.
type Result struct {
	Outcome  Outcome
	Started  time.Time
	Finished time.Time
	Word     string // the result in the words of the host; only a-z, 0-9 and -
	Recent   bool   // it is the last sync, too recent to ask for another one
	Queued   bool   // the one still running started before the request, which waits for it to end
}

// Syncer asks for syncs in a folder.
type Syncer struct {
	dir      string
	asking   sync.Mutex
	stop     chan struct{}
	stopOnce sync.Once
}

// New returns a Syncer for the folder shared with the host.
func New(dir string) *Syncer { return &Syncer{dir: dir, stop: make(chan struct{})} }

// Stop ends every wait. Requests that were made stay.
func (s *Syncer) Stop() { s.stopOnce.Do(func() { close(s.stop) }) }

// Check fails if requests cannot be written in dir.
func Check(dir string) error {
	f, err := os.CreateTemp(dir, ".check-*")
	if err != nil {
		return err
	}
	return errors.Join(f.Close(), os.Remove(f.Name()))
}

// Sync asks for a sync and waits until one that started after the call ends. If
// the last one started less than a minute ago, it returns that one instead.
// When ctx ends, only the wait ends: the request stays.
func (s *Syncer) Sync(ctx context.Context) (Result, error) {
	asked := time.Now().Unix()
	base := s.status()
	if base.settled(asked) && asked-base.started < int64(minInterval/time.Second) {
		r := base.result()
		r.Recent = true
		return r, nil
	}
	request, err := s.ask(asked)
	if err != nil {
		return Result{}, err
	}

	// The times have a resolution of one second, and a sync often starts in
	// the same second in which another one ends. So the end is recognized by a
	// finished that changes, and not only by comparing it with started.
	var ours *status // the first status seen of the sync that took the request
	var before int64 // finished of the sync before ours
	deadline := time.NewTimer(maxWait)
	defer deadline.Stop()
	tick := time.NewTicker(poll)
	defer tick.Stop()
	for taken := false; ; {
		// The status is read first: if the request is there after that, no
		// status read until now is of the sync that will take it.
		st := s.status()
		if !taken {
			info, err := os.Lstat(s.path("request"))
			switch {
			case errors.Is(err, fs.ErrNotExist), err == nil && !same(info, request):
				taken = true
			case err == nil && st.ok:
				base = st
			}
		}
		now := time.Now().Unix()
		if taken && ours == nil && st.ok && st.started >= asked && st.started != base.started {
			ours, before = &st, base.finished
			if !base.settled(now) && st.finished <= st.started {
				// The end of the sync that was running was not seen, so this
				// may be it.
				before = st.finished
			}
		}
		if ours != nil && st.ok && st.finished != before && st.finished >= ours.started && st.finished <= now {
			return status{started: ours.started, finished: st.finished, word: st.word}.result(), nil
		}
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-s.stop:
			return Result{}, ErrStopping
		case <-deadline.C:
			return s.unfinished(ours, st, now), nil
		case <-tick.C:
		}
	}
}

// unfinished says what is known when the time is over.
func (s *Syncer) unfinished(ours *status, st status, now int64) Result {
	if ours != nil {
		return Result{Outcome: Running, Started: time.Unix(ours.started, 0)}
	}
	if _, err := os.Lstat(s.path("request")); err != nil {
		return Result{Outcome: Unknown}
	}
	if st.ok && st.started > st.finished && st.started <= now && now-st.started < int64(maxRunning/time.Second) {
		return Result{Outcome: Running, Started: time.Unix(st.started, 0), Queued: true}
	}
	return Result{Outcome: NoAnswer}
}

// ask leaves a request, unless there is already one: another call, or the
// website, may have made it, and any sync that takes it starts after now.
func (s *Syncer) ask(now int64) (fs.FileInfo, error) {
	s.asking.Lock()
	defer s.asking.Unlock()
	path := s.path("request")
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
		return info, nil
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	// Renaming replaces a link instead of following it, and the host never
	// sees half a file.
	tmp, err := os.CreateTemp(s.dir, ".request-*")
	if err != nil {
		return nil, err
	}
	_, err = fmt.Fprintf(tmp, "requested=%d\n", now)
	err = errors.Join(err, tmp.Chmod(0o644)) // the website may run as another user
	info, statErr := tmp.Stat()
	err = errors.Join(err, statErr, tmp.Close())
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
		return nil, err
	}
	return info, nil
}

// same tells whether a and b are the same request. A new file can get the inode
// of a deleted one.
func same(a, b fs.FileInfo) bool { return os.SameFile(a, b) && a.ModTime().Equal(b.ModTime()) }

func (s *Syncer) path(name string) string { return filepath.Join(s.dir, name) }

// status is the content of the status file.
type status struct {
	ok       bool // it can be trusted; a missing file, before the first sync, counts
	started  int64
	finished int64 // before started while a sync runs
	word     string
}

// settled tells whether no sync was running.
func (st status) settled(now int64) bool {
	return st.ok && st.finished >= st.started && st.finished <= now
}

// result describes a sync that ended.
func (st status) result() Result {
	r := Result{Outcome: Failed, Started: time.Unix(st.started, 0), Finished: time.Unix(st.finished, 0), Word: st.word}
	switch st.word {
	case success:
		r.Outcome = Synced
	case "":
		r.Outcome = Unknown
	}
	return r
}

var wordRE = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

// status reads the status file. Whoever can write in the folder controls it, so
// only a small regular file with the expected values is accepted.
func (s *Syncer) status() status {
	path := s.path("status")
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return status{ok: true}
	}
	if err != nil || !info.Mode().IsRegular() {
		return status{}
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) // a pipe must not block
	if err != nil {
		return status{}
	}
	defer f.Close()
	if opened, err := f.Stat(); err != nil || !os.SameFile(info, opened) {
		return status{} // replaced in between, maybe by a link; the next read tells
	}
	data, err := io.ReadAll(io.LimitReader(f, maxStatusBytes+1))
	if err != nil || len(data) > maxStatusBytes {
		return status{}
	}
	values := map[string]string{}
	for line := range strings.Lines(string(data)) {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			values[key] = value
		}
	}
	started, ok := seconds(values["started"])
	if !ok {
		return status{}
	}
	st := status{ok: true, started: started}
	if v := values["finished"]; v != "" { // empty while the first sync runs
		if st.finished, ok = seconds(v); !ok {
			return status{}
		}
	}
	if wordRE.MatchString(values["result"]) {
		st.word = values["result"]
	}
	return st
}

func seconds(s string) (int64, bool) {
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil && n > 0
}
