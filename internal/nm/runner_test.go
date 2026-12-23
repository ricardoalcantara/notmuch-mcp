package nm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeBin writes a shell script standing in for notmuch. The script can keep
// state in dir (e.g. a counter file) to fail a given number of times.
func fakeBin(t *testing.T, body string) (bin, dir string) {
	t.Helper()
	dir = t.TempDir()
	bin = filepath.Join(dir, "notmuch")
	script := "#!/bin/sh\nDIR=" + dir + "\n" + body + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, dir
}

const modifiedMsg = "A Xapian exception occurred: The revision being read has been discarded - you should call Xapian::Database::reopen()"

// failNTimes fails with the Xapian "modified" error the first n calls, then prints ok.
func failNTimes(n int) string {
	return `c=$(cat $DIR/count 2>/dev/null || echo 0); c=$((c+1)); echo $c > $DIR/count
if [ $c -le ` + string(rune('0'+n)) + ` ]; then echo "` + modifiedMsg + `" >&2; exit 1; fi
printf 'ok:'; for a in "$@"; do printf '[%s]' "$a"; done`
}

func calls(t *testing.T, dir string) string {
	b, _ := os.ReadFile(filepath.Join(dir, "count"))
	return strings.TrimSpace(string(b))
}

func TestRunnerRetriesOnModified(t *testing.T) {
	bin, dir := fakeBin(t, failNTimes(1))
	c := NewCLI(bin, "/etc/notmuch-config", 2)
	c.RetryDelay = time.Millisecond
	out, err := c.Run(context.Background(), []string{"count", "--", "-foo"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if string(out) != "ok:[count][--][-foo]" {
		t.Errorf("out = %q", out)
	}
	if calls(t, dir) != "2" {
		t.Errorf("calls = %s, want 2", calls(t, dir))
	}
}

func TestRunnerBusyAfterSecondFailure(t *testing.T) {
	bin, dir := fakeBin(t, failNTimes(5))
	c := NewCLI(bin, "/etc/notmuch-config", 2)
	c.RetryDelay = time.Millisecond
	_, err := c.Run(context.Background(), []string{"count", "--", "*"})
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("err = %v, want ErrBusy", err)
	}
	if calls(t, dir) != "2" {
		t.Errorf("calls = %s, want exactly 2 (one retry)", calls(t, dir))
	}
}

func TestRunnerOtherErrorNotRetried(t *testing.T) {
	bin, dir := fakeBin(t, `c=$(cat $DIR/count 2>/dev/null || echo 0); echo $((c+1)) > $DIR/count; echo "Error: bad thing" >&2; exit 1`)
	c := NewCLI(bin, "/etc/notmuch-config", 2)
	_, err := c.Run(context.Background(), []string{"show", "--", "x"})
	var ee *ExecError
	if !errors.As(err, &ee) || !strings.Contains(ee.Stderr, "bad thing") || ee.Code != 1 {
		t.Fatalf("err = %#v", err)
	}
	if errors.Is(err, ErrBusy) {
		t.Error("plain error reported as busy")
	}
	if calls(t, dir) != "1" {
		t.Errorf("calls = %s, want 1", calls(t, dir))
	}
}

func TestRunnerTimeout(t *testing.T) {
	bin, _ := fakeBin(t, `exec sleep 5`)
	c := NewCLI(bin, "/etc/notmuch-config", 2)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.Run(ctx, []string{"search", "--", "*"})
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
	if time.Since(start) > time.Second {
		t.Errorf("took %v", time.Since(start))
	}
}

// A query syntax error is the user's to fix: never retried, never "busy".
func TestRunnerParseErrorIsBadQuery(t *testing.T) {
	bin, dir := fakeBin(t, `c=$(cat $DIR/count 2>/dev/null || echo 0); echo $((c+1)) > $DIR/count
printf 'notmuch count: A Xapian exception occurred\nA Xapian exception occurred parsing query: Syntax: <expression> AND <expression>\nQuery string was: foo AND\n' >&2; exit 1`)
	c := NewCLI(bin, "/etc/notmuch-config", 2)
	c.RetryDelay = time.Millisecond
	_, err := c.Run(context.Background(), []string{"count", "--", "foo AND"})
	if !errors.Is(err, ErrBadQuery) || errors.Is(err, ErrBusy) {
		t.Fatalf("err = %v, want ErrBadQuery", err)
	}
	if calls(t, dir) != "1" {
		t.Errorf("calls = %s, want 1", calls(t, dir))
	}
}

// notmuch echoes the query on stderr; words in it must not look like "busy".
func TestRunnerQueryEchoNotBusy(t *testing.T) {
	bin, dir := fakeBin(t, `c=$(cat $DIR/count 2>/dev/null || echo 0); echo $((c+1)) > $DIR/count
printf 'Error: something else\nQuery string was: modified reopen() database lock\n' >&2; exit 1`)
	c := NewCLI(bin, "/etc/notmuch-config", 2)
	c.RetryDelay = time.Millisecond
	_, err := c.Run(context.Background(), []string{"count", "--", "modified"})
	if errors.Is(err, ErrBusy) || calls(t, dir) != "1" {
		t.Errorf("err = %v calls = %s: query echo treated as busy", err, calls(t, dir))
	}
}

// Even if notmuch ends well, its output may be incomplete.
func TestRunnerBusyWithSuccess(t *testing.T) {
	bin, dir := fakeBin(t, `c=$(cat $DIR/count 2>/dev/null || echo 0); echo $((c+1)) > $DIR/count; echo partial; echo "`+modifiedMsg+`" >&2`)
	c := NewCLI(bin, "", 2)
	c.RetryDelay = time.Millisecond
	if out, err := c.Run(context.Background(), []string{"search", "--", "x"}); !errors.Is(err, ErrBusy) || calls(t, dir) != "2" {
		t.Errorf("out = %q, err = %v, calls = %s", out, err, calls(t, dir))
	}
}

// The child gets a fixed environment and nothing else from this process.
func TestRunnerEnv(t *testing.T) {
	t.Setenv("SMTP_PASSWORD_FILE", "leak")
	t.Setenv("NOTMUCH_DATABASE", "/elsewhere")
	t.Setenv("HOME", "/home/user")
	bin, _ := fakeBin(t, `printf '%s|%s|%s|%s' "$NOTMUCH_CONFIG" "$HOME" "$SMTP_PASSWORD_FILE" "$NOTMUCH_DATABASE"`)
	out, err := NewCLI(bin, "/etc/notmuch-config", 1).Run(context.Background(), []string{"count", "--", "*"})
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "/etc/notmuch-config|/home/user||" {
		t.Errorf("child env = %q", out)
	}
}

func TestRunnerOutputLimit(t *testing.T) {
	bin, _ := fakeBin(t, `printf 12345678; [ "$1" = more ] || exit 0; printf 9; exec sleep 5`)
	c := NewCLI(bin, "", 1)
	c.MaxOutput = 8
	if out, err := c.Run(context.Background(), []string{"exact"}); err != nil || string(out) != "12345678" {
		t.Errorf("at the limit: %q, %v", out, err)
	}
	start := time.Now()
	if out, err := c.Run(context.Background(), []string{"more"}); !errors.Is(err, ErrTooBig) || out != nil {
		t.Errorf("over the limit: %q, %v", out, err)
	}
	if time.Since(start) > 3*time.Second {
		t.Errorf("notmuch was not stopped: %v", time.Since(start))
	}
}

func TestRunnerLimitsProcesses(t *testing.T) {
	bin, dir := fakeBin(t, `mkdir $DIR/run.$$; ls -d $DIR/run.* | wc -l >> $DIR/seen; sleep 0.1; rmdir $DIR/run.$$`)
	c := NewCLI(bin, "", 2)
	done := make(chan error, 8)
	for range cap(done) {
		go func() {
			_, err := c.Run(context.Background(), []string{"count"})
			done <- err
		}()
	}
	for range cap(done) {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	seen, _ := os.ReadFile(filepath.Join(dir, "seen"))
	most := 0
	for _, line := range strings.Fields(string(seen)) {
		var n int
		fmt.Sscan(line, &n)
		most = max(most, n)
	}
	if most != 2 {
		t.Errorf("%d processes at once, want 2", most)
	}

	// Waiting for a slot counts towards the time limit.
	c.sem <- struct{}{}
	c.sem <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := c.Run(ctx, []string{"count"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v", err)
	}
}

// Errors are logged, so they must not repeat what notmuch prints.
func TestExecErrorHidesStderr(t *testing.T) {
	bin, _ := fakeBin(t, `echo "Error: secret words in /mail/path" >&2; exit 3`)
	_, err := NewCLI(bin, "", 1).Run(context.Background(), []string{"show", "--", "x"})
	if err == nil || err.Error() != "notmuch show: exit 3" {
		t.Errorf("err = %v", err)
	}
}

func TestRunnerKeepsLittleStderr(t *testing.T) {
	bin, _ := fakeBin(t, `head -c 100000 /dev/zero | tr '\\0' x >&2; exit 1`)
	_, err := NewCLI(bin, "", 1).Run(context.Background(), []string{"show"})
	var failure *ExecError
	if !errors.As(err, &failure) || len(failure.Stderr) != maxStderr {
		t.Errorf("err = %v, %d bytes", err, len(failure.Stderr))
	}
}

func TestRunnerRetriesAfterCrash(t *testing.T) {
	for _, signal := range []string{"ABRT", "SEGV"} {
		bin, dir := fakeBin(t, `c=$(cat $DIR/count 2>/dev/null || echo 0); echo $((c+1)) > $DIR/count
printf partial; [ $c -ge "$1" ] || kill -`+signal+` $$; printf ' and whole'`)
		c := NewCLI(bin, "", 1)
		c.RetryDelay = time.Millisecond
		if out, err := c.Run(context.Background(), []string{"1"}); err != nil || string(out) != "partial and whole" {
			t.Errorf("%s, one crash: %q, %v", signal, out, err)
		}
		os.Remove(filepath.Join(dir, "count"))
		if out, err := c.Run(context.Background(), []string{"9"}); !errors.Is(err, ErrBusy) || out != nil || calls(t, dir) != "2" {
			t.Errorf("%s, always crashing: %q, %v, %s calls", signal, out, err, calls(t, dir))
		}
	}
}
