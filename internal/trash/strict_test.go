package trash

import (
	"strings"
	"testing"

	"github.com/ricardoalcantara/notmuch-mcp/internal/imaptest"
)

// styled is an email with the fields that a strict server rewrites: a quoted
// name, a date in another time zone and an encoded subject.
func styled(id, subject string) string {
	return "Received: from x\nFrom: \"Shop, Example\" <shop@example.com>\nSubject: =?utf-8?Q?Ol=C3=A1_" + subject + "?=\n" +
		"Date: Mon, 02 Mar 2026 10:00:00 -0300\nMessage-ID:\n <" + id + ">\n\nbody\n"
}

func styledSubject(subject string) string { return "=?utf-8?Q?Ol=C3=A1_" + subject + "?=" }

func styledEmail(folder, id, subject string) Email {
	return Email{ID: id, Folder: folder, Header: ParseHeader([]byte(styled(id, subject)))}
}

var strict = map[string]imaptest.Options{
	"move":             {Caps: both, Strict: true},
	"copy and expunge": {Caps: "UIDPLUS", Strict: true},
}

// Some providers find an email only by its Message-ID with < and >, and do not
// send HEADER.FIELDS as they were written.
func TestStrictProviderMoves(t *testing.T) {
	for name, opts := range strict {
		t.Run(name, func(t *testing.T) {
			s, a := start(t, opts)
			s.Add("INBOX", styled("1@example.com", "one"))
			s.Add("INBOX", styled("2@example.com", "two"))
			s.Add("INBOX", raw("3@example.com", "three"))
			for _, r := range move(t, a, styledEmail("INBOX", "1@example.com", "one"), email("INBOX", "3@example.com", "three")) {
				expect(t, r, Moved, "")
			}
			contents(t, s, "INBOX", styledSubject("two"))
			contents(t, s, "Trash", styledSubject("one")+", three")
		})
	}
}

func TestStrictProviderDeletes(t *testing.T) {
	one := styledEmail("INBOX", "1@example.com", "one")
	for name, opts := range strict {
		t.Run(name, func(t *testing.T) {
			s, a := start(t, opts)
			s.Add("Trash", styled("1@example.com", "one")) // older, and identical
			s.Add("INBOX", styled("1@example.com", "one"))
			s.Add("INBOX", styled("2@example.com", "two"))
			expect(t, erase(t, a, one)[0], Deleted, "Only the trash was checked")
			contents(t, s, "INBOX", styledSubject("two"))
			contents(t, s, "Trash", styledSubject("one"))
		})
	}
	t.Run("kept in all mail", func(t *testing.T) {
		s, a := start(t, strict["move"])
		s.Folder("All Mail", `\All`)
		s.Add("All Mail", styled("1@example.com", "one"))
		s.Add("INBOX", styled("1@example.com", "one"))
		expect(t, erase(t, a, one)[0], Unknown, "still has an email like this one")
		contents(t, s, "Trash", "")
	})
}

// Reading the header in another way must not make the comparison weaker.
func TestStrictProviderIdentity(t *testing.T) {
	target := styledEmail("INBOX", "1@example.com", "one")
	original := styled("1@example.com", "one")
	for name, there := range map[string]string{
		"name without quotes": strings.ReplaceAll(original, `"`, ""),
		"date in UTC":         strings.Replace(original, "10:00:00 -0300", "13:00:00 +0000", 1),
		"encoded another way": strings.Replace(original, "=?utf-8?Q?Ol=C3=A1_one?=", "=?UTF-8?b?T2zDoSBvbmU=?=", 1),
		"another subject":     styled("1@example.com", "other"),
	} {
		t.Run(name, func(t *testing.T) {
			if there == original {
				t.Fatal("the same email")
			}
			s, a := start(t, strict["move"])
			s.Add("INBOX", there)
			before := s.Subjects("INBOX")
			expect(t, move(t, a, target)[0], NotMoved, "different header")
			expect(t, erase(t, a, target)[0], NotDeleted, "different header")
			contents(t, s, "INBOX", before)
			contents(t, s, "Trash", "")
		})
	}
}

// A search that finds nothing by mistake must never become a deletion.
func TestSearchThatFindsNothing(t *testing.T) {
	one := email("INBOX", "1@example.com", "one")
	t.Run("in the folder", func(t *testing.T) {
		s, a := start(t, imaptest.Options{Caps: both, Blind: "INBOX"})
		s.Add("INBOX", raw("1@example.com", "one"))
		expect(t, move(t, a, one)[0], NotMoved, "the server does not find it")
		expect(t, erase(t, a, one)[0], NotDeleted, "the server does not find it")
		contents(t, s, "INBOX", "one")
		contents(t, s, "Trash", "")
	})
	t.Run("in all mail", func(t *testing.T) {
		s, a := start(t, imaptest.Options{Caps: both, Blind: "All Mail"})
		s.Folder("All Mail", `\All`)
		s.Add("All Mail", raw("1@example.com", "one"))
		s.Add("INBOX", raw("1@example.com", "one"))
		r := erase(t, a, one)[0]
		expect(t, r, Deleted, "did not find it there before the deletion either")
		if strings.Contains(r.Detail, "nor in") {
			t.Errorf("claims more than it knows: %s", r.Detail)
		}
	})
}

// An answer without the header does not mean that the email is gone.
func TestHeaderThatIsMissing(t *testing.T) {
	one := email("INBOX", "1@example.com", "one")
	// bareFrom leaves the header out from the nth FETCH in the folder.
	bareFrom := func(folder string, n int) func(string) bool {
		return func(f string) bool {
			if f == folder {
				n--
			}
			return f == folder && n <= 0
		}
	}
	t.Run("in the folder", func(t *testing.T) {
		s, a := start(t, imaptest.Options{Caps: both, Bare: bareFrom("INBOX", 1)})
		s.Add("INBOX", raw("1@example.com", "one"))
		expect(t, erase(t, a, one)[0], NotDeleted, "did not show the header")
		contents(t, s, "INBOX", "one")
	})
	t.Run("after the deletion", func(t *testing.T) {
		var s *imaptest.Server
		s, a := start(t, imaptest.Options{Caps: both, Bare: bareFrom("Trash", 2), Hook: func(c string) imaptest.Action {
			if c == "UID EXPUNGE" {
				s.Folder("Trash", "").Messages[0].Deleted = false
			}
			return imaptest.Obey
		}})
		s.Add("INBOX", raw("1@example.com", "one"))
		expect(t, erase(t, a, one)[0], InTrash, "still there")
		contents(t, s, "Trash", "one")
	})
	t.Run("in all mail", func(t *testing.T) {
		s, a := start(t, imaptest.Options{Caps: both, Bare: bareFrom("All Mail", 2)})
		s.Folder("All Mail", `\All`)
		s.Add("All Mail", raw("1@example.com", "one"))
		s.Add("INBOX", raw("1@example.com", "one"))
		expect(t, erase(t, a, one)[0], Unknown, "All Mail")
	})
}
