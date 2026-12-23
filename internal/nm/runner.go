// Package nm runs the notmuch CLI. It is the only code in this program that
// executes anything, and it only uses the read-only subcommands search, show
// and count.
package nm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"time"
)

var (
	// ErrBusy means the index was being written while we read it, twice in a row.
	ErrBusy = errors.New("notmuch: index busy")
	// ErrFileGone means the index lists a file that is no longer there.
	ErrFileGone = errors.New("notmuch: message file missing")
	// ErrTooBig means notmuch printed more than MaxOutput.
	ErrTooBig = errors.New("notmuch: output too big")
)

// ExecError is any other notmuch failure.
type ExecError struct {
	Sub  string
	Code int
	// Stderr can repeat the query and the paths of messages. It is left out
	// of Error so that it does not end up in a log by accident.
	Stderr string
}

func (e *ExecError) Error() string { return fmt.Sprintf("notmuch %s: exit %d", e.Sub, e.Code) }

// Runner executes notmuch with the given arguments and returns its stdout.
type Runner interface {
	Run(ctx context.Context, args []string) ([]byte, error)
}

// CLI runs the real notmuch binary. The context of each call sets its time
// limit, which includes waiting for a free slot and the retry.
type CLI struct {
	Bin        string // absolute path
	Config     string // absolute path of the notmuch configuration
	RetryDelay time.Duration
	MaxOutput  int // bytes of stdout
	sem        chan struct{}
}

// NewCLI returns a runner allowing at most maxConcurrent notmuch processes.
func NewCLI(bin, config string, maxConcurrent int) *CLI {
	return &CLI{
		Bin:        bin,
		Config:     config,
		RetryDelay: 250 * time.Millisecond,
		MaxOutput:  64 << 20,
		sem:        make(chan struct{}, max(maxConcurrent, 1)),
	}
}

var (
	// busyRe matches the errors notmuch prints when another process writes the
	// index while we read it (Xapian DatabaseModifiedError) or holds a lock.
	busyRe = regexp.MustCompile(`(?i)DatabaseModifiedError|revision being read has been discarded|reopen\(\)|unable to get write lock|database lock|write lock`)

	// parseErrRe matches a query syntax error, which is the user's to fix.
	parseErrRe = regexp.MustCompile(`(?i)parsing query(?:: *(.*))?`)

	// goneRe matches a message file that was moved or deleted after indexing.
	goneRe = regexp.MustCompile(`(?m)^Error opening .*: No such file or directory$`)

	// queryEchoRe matches the line where notmuch repeats the query; it is user
	// text and must not be classified.
	queryEchoRe = regexp.MustCompile(`(?m)^Query string was:.*$`)
)

const maxStderr = 4096

// capped keeps the first max bytes and calls full when more arrive. The buffer
// is not embedded: io.Copy would find its ReadFrom and go around Write.
type capped struct {
	buf  bytes.Buffer
	max  int
	full func()
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.max - c.buf.Len(); len(p) > room {
		c.buf.Write(p[:room])
		if c.full != nil {
			c.full()
		}
	} else {
		c.buf.Write(p)
	}
	return len(p), nil
}

// env is the child's whole environment. Nothing else, credentials included,
// is passed on.
func (c *CLI) env() []string {
	return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "LC_ALL=C.UTF-8", "NOTMUCH_CONFIG=" + c.Config}
}

// once runs notmuch a single time.
func (c *CLI) once(ctx context.Context, args []string) ([]byte, error) {
	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	run, stop := context.WithCancelCause(ctx)
	defer stop(nil)

	cmd := exec.CommandContext(run, c.Bin, args...)
	cmd.Env = c.env()
	cmd.Dir = "/"
	cmd.WaitDelay = time.Second
	stdout := capped{max: c.MaxOutput, full: func() { stop(ErrTooBig) }}
	stderr := capped{max: maxStderr}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if cause := context.Cause(run); cause != nil {
		return nil, cause
	}
	said := queryEchoRe.ReplaceAllString(stderr.buf.String(), "")
	switch {
	case busyRe.MatchString(said):
		// Even if notmuch ended well: its output may be incomplete.
		return nil, ErrBusy
	case err == nil:
		return stdout.buf.Bytes(), nil
	case goneRe.MatchString(said):
		return nil, ErrFileGone
	}
	if m := parseErrRe.FindStringSubmatch(said); m != nil {
		return nil, fmt.Errorf("%w: %s", ErrBadQuery, strings.TrimSpace(m[1]))
	}
	failure := &ExecError{Sub: args[0], Code: -1, Stderr: stderr.buf.String()}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		// When the index changes under a search, notmuch crashes halfway
		// through it, without a word: 0.39 aborts, and 0.40 has a segmentation
		// fault.
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() &&
			(status.Signal() == syscall.SIGABRT || status.Signal() == syscall.SIGSEGV) {
			return nil, ErrBusy
		}
		failure.Code = exit.ExitCode()
	} else {
		failure.Stderr = err.Error()
	}
	return nil, failure
}

// Run runs notmuch and returns its stdout. A busy index is retried once.
func (c *CLI) Run(ctx context.Context, args []string) ([]byte, error) {
	out, err := c.once(ctx, args)
	if !errors.Is(err, ErrBusy) {
		return out, err
	}
	select {
	case <-time.After(c.RetryDelay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return c.once(ctx, args)
}
