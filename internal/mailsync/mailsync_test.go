//go:build !windows

package mailsync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ricardoalcantara/notmuch-mcp/internal/hosttest"
)

// run gives the test a fake clock, a folder and a host that synchronizes in 40
// seconds. The host only answers requests after serve is called.
func run(t *testing.T, test func(t *testing.T, s *Syncer, h *hosttest.Host, serve func())) {
	t.Helper()
	t.Parallel()
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		h := &hosttest.Host{T: t, Dir: dir, Takes: 40 * time.Second, Result: "success"}
		stop, done := make(chan struct{}), make(chan struct{})
		served := false
		test(t, New(dir), h, func() {
			served = true
			go func() { defer close(done); h.Serve(stop) }()
		})
		if served {
			close(stop)
			<-done
		}
	})
}

func do(t *testing.T, s *Syncer) Result {
	t.Helper()
	r, err := s.Sync(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func want(t *testing.T, r Result, outcome Outcome, started, finished time.Time) {
	t.Helper()
	if r.Outcome != outcome || !r.Started.Equal(started) || !r.Finished.Equal(finished) {
		t.Errorf("got %+v, want %s from %v to %v", r, outcome, started, finished)
	}
}

func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	return err == nil
}

func names(t *testing.T, dir string) string {
	t.Helper()
	list, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range list {
		out = append(out, e.Name())
	}
	return strings.Join(out, " ")
}

func TestSync(t *testing.T) {
	for name, before := range map[string]func(h *hosttest.Host){
		"first ever": func(h *hosttest.Host) {},
		"after another": func(h *hosttest.Host) {
			h.Write(time.Now().Unix()-600, time.Now().Unix()-560, "exit-code")
		},
		"after one with a clock that was ahead": func(h *hosttest.Host) {
			h.Write(time.Now().Unix()+5000, time.Now().Unix()+5040, "success")
		},
		"after one that never ended": func(h *hosttest.Host) {
			h.Write(time.Now().Unix()-90000, time.Now().Unix()-90600, "success")
		},
		"after a malformed status": func(h *hosttest.Host) { h.WriteRaw("what is this") },
	} {
		t.Run(name, func(t *testing.T) {
			run(t, func(t *testing.T, s *Syncer, h *hosttest.Host, serve func()) {
				before(h)
				serve()
				start := time.Now()
				r := do(t, s)
				want(t, r, Synced, start, start.Add(40*time.Second))
				if took := time.Since(start); took > 42*time.Second {
					t.Errorf("noticed after %v", took)
				}
				if h.Syncs.Load() != 1 || names(t, h.Dir) != "status" {
					t.Errorf("%d syncs, files: %s", h.Syncs.Load(), names(t, h.Dir))
				}
			})
		})
	}
}

// Nothing longer than a second goes by between the start and the end.
func TestInstantSync(t *testing.T) {
	run(t, func(t *testing.T, s *Syncer, h *hosttest.Host, serve func()) {
		h.Takes, h.Result = 0, "exit-code"
		serve()
		r := do(t, s)
		want(t, r, Failed, time.Now().Truncate(time.Second), time.Now().Truncate(time.Second))
	})
}

func TestFailedSync(t *testing.T) {
	run(t, func(t *testing.T, s *Syncer, h *hosttest.Host, serve func()) {
		h.Write(time.Now().Unix()-600, time.Now().Unix()-560, "success")
		h.Result = "exit-code"
		serve()
		start := time.Now()
		r := do(t, s)
		want(t, r, Failed, start, start.Add(40*time.Second))
		if r.Word != "exit-code" || r.Recent {
			t.Errorf("%+v", r)
		}
	})
}

func TestResultMissing(t *testing.T) {
	for _, result := range []string{"", "<b>success</b>", "Success", strings.Repeat("a", 33)} {
		t.Run(result, func(t *testing.T) {
			run(t, func(t *testing.T, s *Syncer, h *hosttest.Host, serve func()) {
				h.Result = result
				serve()
				if r := do(t, s); r.Outcome != Unknown || r.Word != "" {
					t.Errorf("%+v", r)
				}
			})
		})
	}
}

func TestSlowSync(t *testing.T) {
	run(t, func(t *testing.T, s *Syncer, h *hosttest.Host, serve func()) {
		h.Write(time.Now().Unix()-600, time.Now().Unix()-560, "success")
		h.Takes = 10 * time.Minute
		serve()
		start := time.Now()
		r := do(t, s)
		want(t, r, Running, start, time.Time{})
		if took := time.Since(start); took != maxWait || r.Queued {
			t.Errorf("waited %v: %+v", took, r)
		}
	})
}

func TestNobodyAnswers(t *testing.T) {
	for name, status := range map[string]string{
		"never":              "",
		"stopped long ago":   "started=1\nfinished=41\nresult=success\n",
		"died while running": "started=100\nfinished=41\nresult=success\n",
		"malformed":          "started=\n",
		"ahead":              "started=99999999990\nfinished=99999999999\nresult=success\n",
	} {
		t.Run(name, func(t *testing.T) {
			run(t, func(t *testing.T, s *Syncer, h *hosttest.Host, _ func()) {
				if status != "" {
					h.WriteRaw(status)
				}
				start := time.Now()
				want(t, do(t, s), NoAnswer, time.Time{}, time.Time{})
				if took := time.Since(start); took != maxWait {
					t.Errorf("waited %v", took)
				}
				if !exists(t, filepath.Join(h.Dir, "request")) {
					t.Error("the request must stay for when the host is back")
				}
			})
		})
	}
}

// The status is optional for the host: its failure must not stop the sync.
func TestHostTakesTheRequestButSaysNothing(t *testing.T) {
	run(t, func(t *testing.T, s *Syncer, h *hosttest.Host, serve func()) {
		h.Write(time.Now().Unix()-600, time.Now().Unix()-560, "success")
		h.Silent = true
		serve()
		want(t, do(t, s), Unknown, time.Time{}, time.Time{})
	})
}

// A sync that was running may have missed the email, so only the next one counts.
func TestAlreadyRunning(t *testing.T) {
	for _, ago := range []time.Duration{0, 300 * time.Millisecond, time.Second, 20 * time.Second, 39900 * time.Millisecond} {
		t.Run(ago.String(), func(t *testing.T) {
			run(t, func(t *testing.T, s *Syncer, h *hosttest.Host, _ func()) {
				h.Write(time.Now().Unix()-600, time.Now().Unix()-560, "success")
				first, stop, done := time.Now(), make(chan struct{}), make(chan struct{})
				go func() {
					defer close(done)
					h.Sync()
					h.Result = "exit-code"
					h.Serve(stop)
				}()
				time.Sleep(ago)
				synctest.Wait()
				// The host starts again in the same second in which it ends, so
				// the status goes on with finished equal to started.
				r := do(t, s)
				want(t, r, Failed, first.Add(40*time.Second), first.Add(80*time.Second))
				close(stop)
				<-done
				if h.Syncs.Load() != 2 {
					t.Errorf("%d syncs", h.Syncs.Load())
				}
			})
		})
	}
}

// The rare orders of events. The host is played step by step, and in all of
// them a result other than the one of the last sync would be wrong.
func TestRaces(t *testing.T) {
	const old = 600
	for name, tc := range map[string]struct {
		before string
		host   func(h *hosttest.Host, take func())
		want   Outcome
	}{
		// Another sync deleted a request that was not there just before this
		// one was written, and its start was written just after.
		"another starts at the same time": {"", func(h *hosttest.Host, take func()) {
			now := time.Now().Unix()
			h.Write(now, now-old+40, "success")
			time.Sleep(20 * time.Second)
			h.Write(now, now+20, "success")
			take()
			h.Write(now+20, now+20, "success") // the one that counts is running
			time.Sleep(20 * time.Second)
			h.Write(now+20, now+40, "exit-code")
		}, Failed},
		"slow to write that it starts": {"", func(h *hosttest.Host, take func()) {
			now := time.Now().Unix()
			h.Write(now, now-old+40, "success")
			time.Sleep(20 * time.Second)
			h.Write(now, now+20, "success")
			take()
			time.Sleep(3 * time.Second)
			h.Write(now+23, now+20, "success")
			time.Sleep(20 * time.Second)
			h.Write(now+23, now+43, "exit-code")
		}, Failed},
		// Too short to be seen, and followed by another one.
		"two in a row": {"", func(h *hosttest.Host, take func()) {
			now := time.Now().Unix()
			time.Sleep(550 * time.Millisecond)
			take()
			h.Write(now, now, "success")
			time.Sleep(300 * time.Millisecond)
			h.Write(now+1, now, "success")
			time.Sleep(20 * time.Second)
			h.Write(now+1, now+21, "exit-code")
		}, Failed},
		// The website asks for the next one before anybody notices that the
		// request was taken.
		"another request at once": {"", func(h *hosttest.Host, take func()) {
			now := time.Now().Unix()
			time.Sleep(550 * time.Millisecond)
			take()
			h.Write(now, now-old+40, "success")
			path := filepath.Join(h.Dir, "request")
			err := os.WriteFile(path, []byte("requested=1\n"), 0o644)
			if err := errors.Join(err, os.Chtimes(path, time.Now(), time.Now())); err != nil {
				h.T.Error(err)
			}
			time.Sleep(20 * time.Second)
			h.Write(now, now+20, "exit-code")
		}, Failed},
		"an old status turns up": {"garbage", func(h *hosttest.Host, take func()) {
			now := time.Now().Unix()
			time.Sleep(time.Second)
			take()
			h.Write(now-old, now-old+40, "success")
		}, Unknown},
	} {
		t.Run(name, func(t *testing.T) {
			run(t, func(t *testing.T, s *Syncer, h *hosttest.Host, _ func()) {
				time.Sleep(250 * time.Millisecond)
				h.Write(time.Now().Unix()-old, time.Now().Unix()-old+40, "success")
				if tc.before != "" {
					h.WriteRaw(tc.before)
				}
				wait := make(chan Result)
				go func() { r, _ := s.Sync(t.Context()); wait <- r }()
				synctest.Wait()
				tc.host(h, func() {
					if err := os.Remove(filepath.Join(h.Dir, "request")); err != nil {
						t.Error(err)
					}
				})
				if r := <-wait; r.Outcome != tc.want {
					t.Errorf("%+v", r)
				}
			})
		})
	}
}

func TestRunningForTooLong(t *testing.T) {
	run(t, func(t *testing.T, s *Syncer, h *hosttest.Host, _ func()) {
		started := time.Now().Add(-10 * time.Minute)
		h.Write(started.Unix(), started.Unix()-560, "success")
		r := do(t, s)
		want(t, r, Running, started, time.Time{})
		if !r.Queued {
			t.Errorf("%+v", r)
		}
	})
}

// The website shares the folder.
func TestRequestOfTheWebsite(t *testing.T) {
	run(t, func(t *testing.T, s *Syncer, h *hosttest.Host, serve func()) {
		path := filepath.Join(h.Dir, "request")
		if err := os.WriteFile(path, []byte("requested=1\n"), 0o444); err != nil {
			t.Fatal(err)
		}
		before, _ := os.Lstat(path)
		wait := make(chan Result)
		go func() { r, _ := s.Sync(t.Context()); wait <- r }()
		time.Sleep(5 * time.Second)
		if after, err := os.Lstat(path); err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
			t.Error("the pending request was replaced")
		}
		start := time.Now()
		serve()
		want(t, <-wait, Synced, start, start.Add(40*time.Second))
		if h.Syncs.Load() != 1 {
			t.Errorf("%d syncs", h.Syncs.Load())
		}
	})
}

// Another click while the sync runs is for the next one, not for this call.
func TestWebsiteAsksAgainMeanwhile(t *testing.T) {
	run(t, func(t *testing.T, s *Syncer, h *hosttest.Host, serve func()) {
		serve()
		start := time.Now()
		wait := make(chan Result)
		go func() { r, _ := s.Sync(t.Context()); wait <- r }()
		time.Sleep(10 * time.Second)
		if err := os.WriteFile(filepath.Join(h.Dir, "request"), []byte("requested=2, from the website\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		// The next sync starts at once and writes its start, so this one's end
		// can only be seen in finished.
		want(t, <-wait, Synced, start, start.Add(40*time.Second))
	})
}

func TestTwoCallsAtOnce(t *testing.T) {
	run(t, func(t *testing.T, s *Syncer, h *hosttest.Host, serve func()) {
		start := time.Now()
		var wg sync.WaitGroup
		for range 5 {
			wg.Go(func() {
				if r, err := s.Sync(t.Context()); err != nil || r.Outcome != Synced {
					t.Errorf("%+v %v", r, err)
				}
			})
		}
		synctest.Wait()
		serve()
		wg.Wait()
		if h.Syncs.Load() != 1 || time.Since(start) > 42*time.Second {
			t.Errorf("%d syncs in %v", h.Syncs.Load(), time.Since(start))
		}
	})
}

// An agent in a loop gets the last answer, whatever it was.
func TestTooSoon(t *testing.T) {
	for result, outcome := range map[string]Outcome{"success": Synced, "exit-code": Failed} {
		for _, takes := range []time.Duration{0, 40 * time.Second} {
			t.Run(fmt.Sprint(result, takes), func(t *testing.T) {
				run(t, func(t *testing.T, s *Syncer, h *hosttest.Host, serve func()) {
					h.Result, h.Takes = result, takes
					serve()
					start := time.Now()
					do(t, s)
					ended := time.Now()
					for time.Since(start) < 59*time.Second {
						r := do(t, s)
						want(t, r, outcome, start, start.Add(takes))
						if !r.Recent {
							t.Errorf("%+v", r)
						}
						time.Sleep(time.Second)
					}
					if h.Syncs.Load() != 1 {
						t.Errorf("%d syncs, the first ended at %v", h.Syncs.Load(), ended)
					}
					time.Sleep(time.Until(start.Add(time.Minute)))
					if r := do(t, s); r.Recent || h.Syncs.Load() != 2 {
						t.Errorf("after a minute: %+v, %d syncs", r, h.Syncs.Load())
					}
				})
			})
		}
	}
}

func TestCallerLeaves(t *testing.T) {
	run(t, func(t *testing.T, s *Syncer, h *hosttest.Host, serve func()) {
		ctx, cancel := context.WithCancel(t.Context())
		other := make(chan Result)
		go func() { r, _ := s.Sync(t.Context()); other <- r }()
		go func() { time.Sleep(3 * time.Second); cancel() }()
		start := time.Now()
		if _, err := s.Sync(ctx); !errors.Is(err, context.Canceled) || time.Since(start) != 3*time.Second {
			t.Errorf("%v after %v", err, time.Since(start))
		}
		if !exists(t, filepath.Join(h.Dir, "request")) {
			t.Fatal("the request is gone")
		}
		serve()
		if r := <-other; r.Outcome != Synced { // it does not depend on the first caller
			t.Errorf("%+v", r)
		}
	})
}

func TestStop(t *testing.T) {
	run(t, func(t *testing.T, s *Syncer, h *hosttest.Host, _ func()) {
		go func() { time.Sleep(3 * time.Second); s.Stop(); s.Stop() }()
		start := time.Now()
		if _, err := s.Sync(t.Context()); !errors.Is(err, ErrStopping) || time.Since(start) != 3*time.Second {
			t.Errorf("%v after %v", err, time.Since(start))
		}
	})
}

func TestFolderWithoutPermission(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores permissions")
	}
	for name, mode := range map[string]os.FileMode{"read-only": 0o500, "closed": 0} {
		t.Run(name, func(t *testing.T) {
			run(t, func(t *testing.T, s *Syncer, h *hosttest.Host, _ func()) {
				if err := os.Chmod(h.Dir, mode); err != nil {
					t.Fatal(err)
				}
				defer os.Chmod(h.Dir, 0o700)
				start := time.Now()
				_, err := s.Sync(t.Context())
				if !errors.Is(err, os.ErrPermission) || time.Since(start) != 0 {
					t.Errorf("%v after %v", err, time.Since(start))
				}
				if err := Check(h.Dir); !errors.Is(err, os.ErrPermission) {
					t.Errorf("Check: %v", err)
				}
			})
		})
	}
}

func TestCheck(t *testing.T) {
	dir := t.TempDir()
	if err := Check(dir); err != nil || names(t, dir) != "" {
		t.Errorf("%v, files: %q", err, names(t, dir))
	}
	file := filepath.Join(dir, "file")
	os.WriteFile(file, nil, 0o600)
	for _, path := range []string{file, filepath.Join(dir, "missing")} {
		if Check(path) == nil {
			t.Errorf("%s was accepted", path)
		}
	}
}

func TestRequestFile(t *testing.T) {
	run(t, func(t *testing.T, s *Syncer, h *hosttest.Host, _ func()) {
		outside := filepath.Join(t.TempDir(), "outside")
		os.WriteFile(outside, []byte("precious"), 0o644)
		path := filepath.Join(h.Dir, "request")
		if err := os.Symlink(outside, path); err != nil {
			t.Fatal(err)
		}
		want(t, do(t, s), NoAnswer, time.Time{}, time.Time{})
		if data, _ := os.ReadFile(outside); string(data) != "precious" {
			t.Errorf("the target of the link has %q", data)
		}
		info, err := os.Lstat(path)
		if err != nil || info.Mode() != 0o644 {
			t.Fatalf("%v %v", info.Mode(), err)
		}
		data, _ := os.ReadFile(path)
		if got, want := string(data), fmt.Sprintf("requested=%d\n", time.Now().Add(-maxWait).Unix()); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	})
}

func TestRequestCannotBeWritten(t *testing.T) {
	run(t, func(t *testing.T, s *Syncer, h *hosttest.Host, _ func()) {
		if err := os.Mkdir(filepath.Join(h.Dir, "request"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Sync(t.Context()); err == nil {
			t.Error("no error")
		}
		if got := names(t, h.Dir); got != "request" {
			t.Errorf("files left behind: %s", got)
		}
	})
}

// None of these is a sync that succeeded a moment ago.
func TestUntrustedStatus(t *testing.T) {
	now := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).Unix() // the clock of synctest
	good := fmt.Sprintf("started=%d\nfinished=%d\nresult=success\n", now-30, now-10)
	put := func(content string) func(t *testing.T, path string) {
		return func(t *testing.T, path string) { os.WriteFile(path, []byte(content), 0o644) }
	}
	for name, create := range map[string]func(t *testing.T, path string){
		"empty":            put(""),
		"incomplete":       put(fmt.Sprintf("finished=%d\nresult=success\n", now-10)),
		"negative":         put(fmt.Sprintf("started=-%d\nfinished=%d\nresult=success\n", now, now-10)),
		"very negative":    put("started=-9223372036854775808\nfinished=-9223372036854775808\nresult=success\n"),
		"not a number":     put(fmt.Sprintf("started=0x1\nfinished=%d\nresult=success\n", now-10)),
		"too big a number": put(fmt.Sprintf("started=%d\nfinished=99999999999999999999999\nresult=success\n", now-30)),
		"ahead":            put(fmt.Sprintf("started=%d\nfinished=%d\nresult=success\n", now+10, now+50)),
		"ends ahead":       put(fmt.Sprintf("started=%d\nfinished=%d\nresult=success\n", now-30, now+50)),
		"too long":         put(good + strings.Repeat("#", 5000)),
		"link": func(t *testing.T, path string) {
			target := filepath.Join(t.TempDir(), "target")
			os.WriteFile(target, []byte(good), 0o644)
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
		},
		"folder": func(t *testing.T, path string) { os.Mkdir(path, 0o700) },
		"pipe": func(t *testing.T, path string) {
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			run(t, func(t *testing.T, s *Syncer, h *hosttest.Host, _ func()) {
				create(t, filepath.Join(h.Dir, "status"))
				if r := do(t, s); r.Outcome == Synced || r.Recent {
					t.Errorf("%+v", r)
				}
			})
		})
	}
	t.Run("control", func(t *testing.T) {
		run(t, func(t *testing.T, s *Syncer, h *hosttest.Host, _ func()) {
			h.WriteRaw(good)
			if r := do(t, s); r.Outcome != Synced || !r.Recent {
				t.Errorf("%+v", r)
			}
		})
	})
}
