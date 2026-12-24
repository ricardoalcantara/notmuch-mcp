// Package nmtest builds small mail stores of invented messages, and indexes
// them with the real notmuch, for tests.
package nmtest

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Store is a Maildir and the notmuch configuration that points to it.
type Store struct {
	Bin    string // notmuch
	Dir    string // the Maildir
	Config string
	t      testing.TB
	n      int
}

// Epoch is the date of the first message that tests usually write.
var Epoch = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

// Notmuch returns the path of notmuch. Without it the test is skipped, except
// in CI, where it fails.
func Notmuch(t testing.TB) string {
	t.Helper()
	bin, err := exec.LookPath("notmuch")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("notmuch is not installed")
		}
		t.Skip("notmuch is not installed")
	}
	return bin
}

// New returns an empty store that uses the notmuch in PATH.
func New(t testing.TB) *Store {
	t.Helper()
	s := NewMaildir(t)
	s.Bin = Notmuch(t)
	return s
}

// NewMaildir returns an empty store that Index cannot index.
func NewMaildir(t testing.TB) *Store {
	t.Helper()
	root := t.TempDir()
	s := &Store{Dir: filepath.Join(root, "mail"), Config: filepath.Join(root, "notmuch-config"), t: t}
	for _, sub := range []string{"cur", "new", "tmp"} {
		if err := os.MkdirAll(filepath.Join(s.Dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	s.Configure("")
	return s
}

// WriteScript writes a program. A process that another test starts at the same
// time would inherit the open file, and running it would then fail with "text
// file busy", so no process starts meanwhile.
func WriteScript(t testing.TB, path, content string) {
	t.Helper()
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

// Configure writes the configuration, hiding messages with the excluded tags.
func (s *Store) Configure(excludeTags string) {
	s.t.Helper()
	config := "[database]\npath=" + s.Dir + "\n[search]\nexclude_tags=" + excludeTags + "\n[maildir]\nsynchronize_flags=false\n"
	if err := os.WriteFile(s.Config, []byte(config), 0o644); err != nil {
		s.t.Fatal(err)
	}
}

// Add writes a message as is and returns its path.
func (s *Store) Add(raw string) string { return s.AddTo("", raw) }

// AddTo writes a message as is in a folder, such as account/INBOX, and returns
// its path.
func (s *Store) AddTo(folder, raw string) string {
	s.t.Helper()
	s.n++
	dir := filepath.Join(s.Dir, folder)
	for _, sub := range []string{"cur", "new", "tmp"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			s.t.Fatal(err)
		}
	}
	path := filepath.Join(dir, "cur", fmt.Sprintf("%06d.fixture:2,S", s.n))
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		s.t.Fatal(err)
	}
	return path
}

// Mail describes a message; empty fields get a default.
type Mail struct {
	ID      string // without <>
	From    string
	Subject string // already encoded
	Date    time.Time
	ReplyTo string // id of the message it answers
	Headers string // extra lines, each ending in \n; may set Content-Type
	Body    string
}

// Write adds a message. Without a date it has no Date header.
func (s *Store) Write(m Mail) string {
	s.t.Helper()
	if m.From == "" {
		m.From = "Ana <ana@example.com>"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\nTo: Bob <bob@example.com>\nSubject: %s\nMessage-ID: <%s>\n", m.From, m.Subject, m.ID)
	if !m.Date.IsZero() {
		fmt.Fprintf(&b, "Date: %s\n", m.Date.Format(time.RFC1123Z))
	}
	if m.ReplyTo != "" {
		fmt.Fprintf(&b, "In-Reply-To: <%[1]s>\nReferences: <%[1]s>\n", m.ReplyTo)
	}
	return s.Add(b.String() + m.Headers + "\n" + m.Body)
}

// Run runs notmuch, including the commands that write.
func (s *Store) Run(args ...string) string {
	s.t.Helper()
	cmd := exec.Command(s.Bin, args...)
	cmd.Env = append(os.Environ(), "NOTMUCH_CONFIG="+s.Config, "LC_ALL=C.UTF-8")
	out, err := cmd.CombinedOutput()
	if err != nil {
		s.t.Fatalf("notmuch %q: %v\n%s", args, err, out)
	}
	return string(out)
}

// Index indexes the new messages.
func (s *Store) Index() {
	s.t.Helper()
	s.Run("new", "--quiet")
}
