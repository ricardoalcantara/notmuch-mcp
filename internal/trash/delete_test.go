package trash

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ricardoalcantara/notmuch-mcp/internal/imaptest"
)

// erase deletes for good, waiting only a little for the provider.
func erase(t *testing.T, a Account, emails ...Email) []Result {
	t.Helper()
	return eraseWaiting(t, a, time.Second, emails...)
}

func eraseWaiting(t *testing.T, a Account, settle time.Duration, emails ...Email) []Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	m := New(a, 2*time.Second)
	m.settle, m.every = settle, 20*time.Millisecond
	begin := time.Now()
	got := m.Delete(ctx, emails)
	if d := time.Since(begin); d > 15*time.Second {
		t.Errorf("took %v", d)
	}
	if len(got) != len(emails) {
		t.Fatalf("%d results for %d emails", len(got), len(emails))
	}
	for _, r := range got {
		if strings.ContainsAny(r.Detail, "\r\n\u202E") || r.Detail == "" {
			t.Errorf("bad detail %q", r.Detail)
		}
	}
	return got
}

// nth acts on the nth time that a command arrives.
func nth(command string, n int, action imaptest.Action) func(string) imaptest.Action {
	var mu sync.Mutex
	seen := 0
	return func(c string) imaptest.Action {
		mu.Lock()
		defer mu.Unlock()
		if c == command {
			if seen++; seen == n {
				return action
			}
		}
		return imaptest.Obey
	}
}

// The trash already has an email that someone else marked as deleted, and an
// older email that is identical to one of the approved ones. Both must survive.
func TestDeletesOnlyWhatWasAsked(t *testing.T) {
	for name, opts := range map[string]imaptest.Options{
		"move":             {Caps: both},
		"move, tagged":     {Caps: both, TaggedCopyUID: true},
		"copy and expunge": {Caps: "UIDPLUS"},
	} {
		t.Run(name, func(t *testing.T) {
			s, a := start(t, opts)
			s.Add("Trash", raw("old@example.com", "old")).Deleted = true
			s.Add("Trash", raw("1@example.com", "mail 1"))
			for i := range 4 {
				s.Add("INBOX", raw(fmt.Sprintf("%d@example.com", i), fmt.Sprintf("mail %d", i))).Deleted = i == 0
			}
			s.Add("Folder/Sub", raw("x@example.com", "other"))
			for _, r := range erase(t, a, email("INBOX", "1@example.com", "mail 1"), email("Folder/Sub", "x@example.com", "other"), email("INBOX", "3@example.com", "mail 3")) {
				// Nothing marks a folder with all the email, and the answer says so.
				expect(t, r, Deleted, "Only the trash was checked")
			}
			contents(t, s, "INBOX", "mail 0 (deleted), mail 2")
			contents(t, s, "Folder/Sub", "")
			contents(t, s, "Trash", "old (deleted), mail 1")
			for _, c := range s.Commands() {
				if c == "EXPUNGE" || c == "CLOSE" {
					t.Errorf("the client sent %s", c)
				}
			}
		})
	}
}

func TestDeleteNeedsUIDPlus(t *testing.T) {
	s, a := start(t, imaptest.Options{Caps: "MOVE"})
	s.Add("INBOX", raw("1@example.com", "one"))
	expect(t, erase(t, a, email("INBOX", "1@example.com", "one"))[0], NotDeleted, "UIDPLUS")
	contents(t, s, "INBOX", "one")
	contents(t, s, "Trash", "")
}

func TestDeleteIdentity(t *testing.T) {
	one := email("INBOX", "1@example.com", "one")
	t.Run("another email, same id", func(t *testing.T) {
		s, a := start(t, imaptest.Options{Caps: both})
		s.Add("INBOX", raw("1@example.com", "other"))
		expect(t, erase(t, a, one)[0], NotDeleted, "different")
		contents(t, s, "INBOX", "other")
	})
	t.Run("twice, one approved", func(t *testing.T) {
		s, a := start(t, imaptest.Options{Caps: both})
		s.Add("INBOX", raw("1@example.com", "one"))
		s.Add("INBOX", raw("1@example.com", "one"))
		expect(t, erase(t, a, one)[0], NotDeleted, "2 ")
		contents(t, s, "INBOX", "one, one")
	})
	t.Run("twice, both approved", func(t *testing.T) {
		s, a := start(t, imaptest.Options{Caps: both})
		s.Add("INBOX", raw("1@example.com", "one"))
		s.Add("INBOX", raw("1@example.com", "one"))
		for _, r := range erase(t, a, one, one) {
			expect(t, r, Deleted, "")
		}
		contents(t, s, "INBOX", "")
		contents(t, s, "Trash", "")
	})
	t.Run("already in the trash", func(t *testing.T) {
		s, a := start(t, imaptest.Options{Caps: both})
		s.Add("Trash", raw("1@example.com", "one"))
		expect(t, erase(t, a, email("Trash", "1@example.com", "one"))[0], NotDeleted, "already in the trash")
		contents(t, s, "Trash", "one")
	})
	t.Run("folder renumbered midway", func(t *testing.T) {
		var s *imaptest.Server
		moves := 0
		s, a := start(t, imaptest.Options{Caps: both, Hook: func(c string) imaptest.Action {
			if c == "UID EXPUNGE" {
				if moves++; moves == 1 {
					s.Renumber("INBOX")
				}
			}
			return imaptest.Obey
		}})
		for range 2 {
			s.Add("INBOX", raw("1@example.com", "one"))
		}
		s.Add("INBOX", raw("2@example.com", "two"))
		s.Add("INBOX", raw("3@example.com", "three"))
		got := erase(t, a, one, one)
		expect(t, got[0], Deleted, "")
		expect(t, got[1], NotDeleted, "renumbered")
		contents(t, s, "INBOX", "three, two, one")
	})
}

// Where the server says that the email went is not trusted blindly.
func TestDeleteChecksTheTrash(t *testing.T) {
	why := map[string]string{"absent": "clearly", "range from the email": "clearly", "several destinations": "clearly", "old numbering": "renumbered"}
	for name, copyUID := range map[string]func(validity, from, to uint32) string{
		"absent":               func(_, _, _ uint32) string { return "" },
		"another email":        func(v, from, _ uint32) string { return fmt.Sprintf("%d %d 1", v, from) },
		"nothing there":        func(v, from, _ uint32) string { return fmt.Sprintf("%d %d 99", v, from) },
		"old numbering":        func(v, from, to uint32) string { return fmt.Sprintf("%d %d %d", v+1, from, to) },
		"for another email":    func(v, from, to uint32) string { return fmt.Sprintf("%d %d %d", v, from+1, to) },
		"range from the email": func(v, from, to uint32) string { return fmt.Sprintf("%d %d %d:%d", v, from, to, to+1) },
		"several destinations": func(v, from, to uint32) string { return fmt.Sprintf("%d %d 1:%d", v, from, to) },
	} {
		for _, caps := range []string{both, "UIDPLUS"} {
			t.Run(name+" "+caps, func(t *testing.T) {
				s, a := start(t, imaptest.Options{Caps: caps, CopyUID: copyUID})
				s.Add("Trash", raw("old@example.com", "old"))
				s.Add("INBOX", raw("1@example.com", "one"))
				expect(t, erase(t, a, email("INBOX", "1@example.com", "one"))[0], InTrash, why[name])
				contents(t, s, "INBOX", "")
				contents(t, s, "Trash", "old, one")
			})
		}
	}
	t.Run("read-only", func(t *testing.T) {
		s, a := start(t, imaptest.Options{Caps: "MOVE UIDPLUS"})
		s.Folder("Trash", "").ReadOnly = true
		s.Add("INBOX", raw("1@example.com", "one"))
		expect(t, erase(t, a, email("INBOX", "1@example.com", "one"))[0], InTrash, "read-only")
		contents(t, s, "Trash", "one")
	})
}

// Something goes wrong while the first of two emails is handled.
func TestDeleteInterrupted(t *testing.T) {
	const kept, unsure = "one", "one (deleted)"
	for _, tc := range []struct {
		command string
		n       int
		action  imaptest.Action
		status  Status
		inbox   string
		trash   string
		second  Status
	}{
		{"UID MOVE", 1, imaptest.Refuse, NotDeleted, "one", "", Deleted},
		{"UID MOVE", 1, imaptest.DropBefore, Unknown, "one, two", "", NotDeleted},
		{"UID MOVE", 1, imaptest.DropAfter, Unknown, "two", kept, NotDeleted},
		{"SELECT", 2, imaptest.Refuse, InTrash, "", kept, Deleted},
		{"SELECT", 2, imaptest.DropBefore, InTrash, "two", kept, NotDeleted},
		{"SELECT", 2, imaptest.Stall, InTrash, "two", kept, NotDeleted},
		{"UID FETCH", 2, imaptest.Refuse, InTrash, "", kept, Deleted},
		{"UID FETCH", 2, imaptest.DropAfter, InTrash, "two", kept, NotDeleted},
		{"UID STORE", 1, imaptest.Refuse, InTrash, "", kept, Deleted},
		{"UID STORE", 1, imaptest.DropBefore, Unknown, "two", kept, NotDeleted},
		{"UID STORE", 1, imaptest.DropAfter, Unknown, "two", unsure, NotDeleted},
		{"UID EXPUNGE", 1, imaptest.Refuse, InTrash, "", unsure, Deleted},
		{"UID EXPUNGE", 1, imaptest.DropBefore, Unknown, "two", unsure, NotDeleted},
		{"UID EXPUNGE", 1, imaptest.DropAfter, Unknown, "two", "", NotDeleted},
		{"UID FETCH", 3, imaptest.Refuse, Unknown, "", "", Deleted},
		{"UID FETCH", 3, imaptest.DropBefore, Unknown, "two", "", NotDeleted},
	} {
		t.Run(fmt.Sprintf("%s %d %d", tc.command, tc.n, tc.action), func(t *testing.T) {
			t.Parallel()
			s, a := start(t, imaptest.Options{Caps: both, Hook: nth(tc.command, tc.n, tc.action)})
			s.Add("INBOX", raw("1@example.com", "one"))
			s.Add("INBOX", raw("2@example.com", "two"))
			got := erase(t, a, email("INBOX", "1@example.com", "one"), email("INBOX", "2@example.com", "two"))
			expect(t, got[0], tc.status, "")
			expect(t, got[1], tc.second, "")
			contents(t, s, "INBOX", tc.inbox)
			contents(t, s, "Trash", tc.trash)
			if n := len(slices.DeleteFunc(s.Commands(), func(c string) bool { return c != "LOGIN" })); n != 1 {
				t.Errorf("connected %d times", n)
			}
		})
	}
}

// Some servers answer that they expunged an email and keep it.
func TestDeleteThatDoesNothing(t *testing.T) {
	var s *imaptest.Server
	s, a := start(t, imaptest.Options{Caps: both, Hook: func(c string) imaptest.Action {
		if c == "UID EXPUNGE" {
			s.Folder("Trash", "").Messages[0].Deleted = false
		}
		return imaptest.Obey
	}})
	s.Add("INBOX", raw("1@example.com", "one"))
	expect(t, erase(t, a, email("INBOX", "1@example.com", "one"))[0], InTrash, "still")
	contents(t, s, "Trash", "one")
}

// A provider with labels can take an email out of the trash and keep it in the
// folder that has everything, or take a while to update that folder.
func TestDeleteLooksInAllMail(t *testing.T) {
	for name, tc := range map[string]struct {
		looks   int // it disappears at this look, and the first is before the deletion; 0 is never
		refuse  string
		status  Status
		detail  string
		subject string
	}{
		"gone at once": {2, "", Deleted, "nor in the folder All Mail", "one"},
		"gone late":    {5, "", Deleted, "nor in the folder All Mail", "one"},
		"never gone":   {0, "", Unknown, "All Mail", "one"},
		"cannot look":  {0, "EXAMINE", Unknown, "All Mail", "one"},
		// Someone else's email with the same Message-ID is not the deleted one.
		"another email there": {0, "", Deleted, "did not find it there before", "other"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var s *imaptest.Server
			var mu sync.Mutex
			looks := 0
			s, a := start(t, imaptest.Options{Caps: both, Hook: func(c string) imaptest.Action {
				mu.Lock()
				defer mu.Unlock()
				if c == "EXAMINE" {
					if looks++; looks == tc.looks {
						s.Remove("All Mail", "one")
					}
				}
				if c == tc.refuse {
					return imaptest.Refuse
				}
				return imaptest.Obey
			}})
			s.Folder("All Mail", `\All`)
			s.Add("All Mail", raw("1@example.com", tc.subject))
			s.Add("INBOX", raw("1@example.com", "one"))
			s.Add("INBOX", raw("2@example.com", "two"))
			settle := 12 * time.Second // more than enough on a slow machine
			if name == "never gone" {
				settle = time.Second
			}
			got := eraseWaiting(t, a, settle, email("INBOX", "1@example.com", "one"), email("INBOX", "2@example.com", "two"), email("INBOX", "3@example.com", "three"))
			expect(t, got[0], tc.status, tc.detail)
			if tc.refuse == "" {
				expect(t, got[1], Deleted, "")
			} else {
				expect(t, got[1], Unknown, "")
			}
			expect(t, got[2], NotDeleted, "not in the folder")
			contents(t, s, "Trash", "")
		})
	}
	t.Run("nothing deleted, no second look", func(t *testing.T) {
		s, a := start(t, imaptest.Options{Caps: both})
		s.Folder("All Mail", `\All`)
		erase(t, a, email("INBOX", "3@example.com", "three"))
		if n := len(slices.DeleteFunc(s.Commands(), func(c string) bool { return c != "EXAMINE" })); n != 1 {
			t.Errorf("looked %d times", n)
		}
	})
	t.Run("connection fails at the first look", func(t *testing.T) {
		for _, command := range []string{"EXAMINE", "UID SEARCH", "UID FETCH"} {
			s, a := start(t, imaptest.Options{Caps: both, Hook: nth(command, 1, imaptest.DropBefore)})
			s.Folder("All Mail", `\All`)
			s.Add("All Mail", raw("1@example.com", "one"))
			s.Add("INBOX", raw("1@example.com", "one"))
			expect(t, erase(t, a, email("INBOX", "1@example.com", "one"))[0], NotDeleted, "before this email was tried")
			contents(t, s, "INBOX", "one")
			contents(t, s, "Trash", "")
		}
	})
	t.Run("connection fails later", func(t *testing.T) {
		s, a := start(t, imaptest.Options{Caps: both, Hook: nth("UID MOVE", 2, imaptest.DropBefore)})
		s.Folder("All Mail", `\All`)
		s.Add("INBOX", raw("1@example.com", "one"))
		s.Add("INBOX", raw("2@example.com", "two"))
		for _, r := range erase(t, a, email("INBOX", "1@example.com", "one"), email("INBOX", "2@example.com", "two")) {
			expect(t, r, Unknown, "")
		}
	})
}
