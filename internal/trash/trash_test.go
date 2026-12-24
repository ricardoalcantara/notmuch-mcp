package trash

import (
	"context"
	"crypto/x509"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ricardoalcantara/notmuch-mcp/internal/imaptest"
	"github.com/ricardoalcantara/notmuch-mcp/internal/smtptest"
)

func raw(id, subject string) string {
	return fmt.Sprintf("Received: from x\nFrom: Ana <ana@example.com>\nSubject: %s\nDate: Mon, 02 Mar 2026 10:00:00 +0000\nMessage-ID: <%s>\n\nbody of %s\n", subject, id, subject)
}

func email(folder, id, subject string) Email {
	return Email{ID: id, Folder: folder, Header: ParseHeader([]byte(raw(id, subject)))}
}

const both = "MOVE UIDPLUS"

func start(t *testing.T, opts imaptest.Options) (*imaptest.Server, Account) {
	t.Helper()
	if opts.Cert.CAPEM == nil {
		opts.Cert = smtptest.SelfSigned(t)
	}
	s := imaptest.Start(t, opts)
	s.Folder("INBOX", "")
	s.Folder("Trash", `\HasNoChildren \Trash`)
	return s, Account{Name: "a", Dir: "/mail/a", Host: "127.0.0.1", Port: s.Port, ImplicitTLS: !opts.StartTLS, RootCAs: opts.Cert.Pool(),
		Username: imaptest.Username, Password: imaptest.Password}
}

func move(t *testing.T, a Account, emails ...Email) []Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	begin := time.Now()
	got := New(a, 2*time.Second).Move(ctx, emails)
	if d := time.Since(begin); d > 15*time.Second {
		t.Errorf("took %v", d)
	}
	if len(got) != len(emails) {
		t.Fatalf("%d results for %d emails", len(got), len(emails))
	}
	for _, r := range got {
		if strings.ContainsAny(r.Detail, "\r\n\u202E") || strings.Contains(r.Detail, imaptest.Password) || r.Detail == "" {
			t.Errorf("bad detail %q", r.Detail)
		}
	}
	return got
}

func expect(t *testing.T, got Result, status Status, detail string) {
	t.Helper()
	if got.Status != status || !strings.Contains(got.Detail, detail) {
		t.Errorf("got %+v, want %s with %q", got, status, detail)
	}
}

func contents(t *testing.T, s *imaptest.Server, folder, want string) {
	t.Helper()
	if got := s.Subjects(folder); got != want {
		t.Errorf("%s has %q, want %q", folder, got, want)
	}
}

// Another email of the folder was marked as deleted by someone else, and must
// survive, whatever the server supports.
func TestMovesOnlyWhatWasAsked(t *testing.T) {
	for name, opts := range map[string]imaptest.Options{
		"move":             {Caps: both},
		"move alone":       {Caps: "MOVE"},
		"copy and expunge": {Caps: "UIDPLUS"},
		"starttls":         {Caps: both, StartTLS: true},
		"special use":      {Caps: both + " SPECIAL-USE LIST-EXTENDED"},
	} {
		t.Run(name, func(t *testing.T) {
			s, a := start(t, opts)
			for i := range 4 {
				s.Add("INBOX", raw(fmt.Sprintf("%d@example.com", i), fmt.Sprintf("mail %d", i))).Deleted = i == 0
			}
			s.Add("Folder/Sub", raw("x@example.com", "other"))
			got := move(t, a, email("INBOX", "1@example.com", "mail 1"), email("Folder/Sub", "x@example.com", "other"), email("INBOX", "3@example.com", "mail 3"))
			for _, r := range got {
				expect(t, r, Moved, "trash")
			}
			contents(t, s, "INBOX", "mail 0 (deleted), mail 2")
			contents(t, s, "Folder/Sub", "")
			contents(t, s, "Trash", "mail 1, mail 3, other")
			for _, c := range s.Commands() {
				if c == "EXPUNGE" || c == "CLOSE" {
					t.Errorf("the client sent %s", c)
				}
			}
			if !slices.Contains(s.Commands(), "LOGOUT") {
				t.Error("the client did not log out")
			}
		})
	}
}

func TestServerThatCannotMoveSafely(t *testing.T) {
	s, a := start(t, imaptest.Options{})
	s.Add("INBOX", raw("1@example.com", "one"))
	expect(t, move(t, a, email("INBOX", "1@example.com", "one"))[0], NotMoved, "MOVE")
	contents(t, s, "INBOX", "one")
	contents(t, s, "Trash", "")
}

func TestRefusals(t *testing.T) {
	for _, tc := range []struct {
		caps, refuse, detail, inbox, trash string
	}{
		{both, "LOGIN", "log in", "one, two", ""},
		{both, "CAPABILITY", "", "one, two", ""},
		{both, "LIST", "folders", "one, two", ""},
		{both, "SELECT", "open the folder", "one, two", ""},
		{both, "UID SEARCH", "search", "one, two", ""},
		{both, "UID FETCH", "check", "one, two", ""},
		{both, "UID MOVE", "refused", "one, two", ""},
		// The original must not even be marked: the library's own fallback
		// would have deleted it for good.
		{"UIDPLUS", "UID COPY", "refused", "one, two", ""},
		{"UIDPLUS", "UID STORE", "copy", "one, two", "one, two"},
		{"UIDPLUS", "UID EXPUNGE", "copy", "one (deleted), two (deleted)", "one, two"},
	} {
		t.Run(tc.caps+" "+tc.refuse, func(t *testing.T) {
			s, a := start(t, imaptest.Options{Caps: tc.caps, Hook: func(c string) imaptest.Action {
				if c == tc.refuse {
					return imaptest.Refuse
				}
				return imaptest.Obey
			}})
			s.Add("INBOX", raw("1@example.com", "one"))
			s.Add("INBOX", raw("2@example.com", "two"))
			for _, r := range move(t, a, email("INBOX", "1@example.com", "one"), email("INBOX", "2@example.com", "two")) {
				expect(t, r, NotMoved, tc.detail)
			}
			contents(t, s, "INBOX", tc.inbox)
			contents(t, s, "Trash", tc.trash)
		})
	}
}

// The connection fails while the second of three emails is handled.
func TestConnectionFailsMidway(t *testing.T) {
	for _, tc := range []struct {
		caps, command string
		action        imaptest.Action
		status        Status
		inbox         string
	}{
		{both, "UID SEARCH", imaptest.DropBefore, NotMoved, "two, three"},
		{both, "UID FETCH", imaptest.DropAfter, NotMoved, "two, three"},
		{both, "UID MOVE", imaptest.DropBefore, Unknown, "two, three"},
		{both, "UID MOVE", imaptest.DropAfter, Unknown, "three"},
		{both, "UID MOVE", imaptest.Stall, Unknown, "two, three"},
		{"UIDPLUS", "UID COPY", imaptest.DropAfter, Unknown, "two, three"},
		{"UIDPLUS", "UID STORE", imaptest.DropAfter, Unknown, "two (deleted), three"},
		{"UIDPLUS", "UID EXPUNGE", imaptest.DropAfter, Unknown, "three"},
	} {
		t.Run(fmt.Sprintf("%s %d", tc.command, tc.action), func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			seen := 0
			s, a := start(t, imaptest.Options{Caps: tc.caps, Hook: func(c string) imaptest.Action {
				mu.Lock()
				defer mu.Unlock()
				if c == tc.command {
					if seen++; seen == 2 {
						return tc.action
					}
				}
				return imaptest.Obey
			}})
			var emails []Email
			for i, subject := range []string{"one", "two", "three"} {
				id := fmt.Sprintf("%d@example.com", i)
				s.Add("INBOX", raw(id, subject))
				emails = append(emails, email("INBOX", id, subject))
			}
			got := move(t, a, emails...)
			expect(t, got[0], Moved, "")
			expect(t, got[1], tc.status, "")
			expect(t, got[2], NotMoved, "before")
			contents(t, s, "INBOX", tc.inbox)
			if n := len(slices.DeleteFunc(s.Commands(), func(c string) bool { return c != "LOGIN" })); n != 1 {
				t.Errorf("connected %d times", n)
			}
		})
	}
}

func TestCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s, a := start(t, imaptest.Options{Caps: both, Hook: func(c string) imaptest.Action {
		if c == "UID MOVE" {
			cancel()
			return imaptest.Stall
		}
		return imaptest.Obey
	}})
	s.Add("INBOX", raw("1@example.com", "one"))
	begin := time.Now()
	expect(t, New(a, time.Minute).Move(ctx, []Email{email("INBOX", "1@example.com", "one")})[0], Unknown, "")
	if time.Since(begin) > 5*time.Second {
		t.Error("did not stop")
	}
	expect(t, New(a, time.Minute).Move(ctx, []Email{email("INBOX", "1@example.com", "one")})[0], NotMoved, "")
}

// What is on the server must be what was shown to the user.
func TestIdentity(t *testing.T) {
	target := email("INBOX", "1@example.com", "one")
	twoIDs := strings.Replace(raw("1@example.com", "one"), "\n\n", "\nMessage-ID: <2@example.com>\n\n", 1)
	folded := strings.Replace(raw("1@example.com", "one"), "Ana <ana", "Ana\n\t<ana", 1)
	for name, tc := range map[string]struct {
		inbox  []string
		emails []Email
		status Status
		detail string
		left   string
	}{
		"not there":              {[]string{raw("2@example.com", "two")}, []Email{target}, NotMoved, "not in the folder", "two"},
		"id is part of another":  {[]string{raw("11@example.com", "one")}, []Email{target}, NotMoved, "not in the folder", "one"},
		"another email, same id": {[]string{raw("1@example.com", "other")}, []Email{target}, NotMoved, "different", "other"},
		"both, same id":          {[]string{raw("1@example.com", "other"), raw("1@example.com", "one")}, []Email{target}, Moved, "", "other"},
		"twice, one approved":    {[]string{raw("1@example.com", "one"), raw("1@example.com", "one")}, []Email{target}, NotMoved, "2 ", "one, one"},
		"twice, both approved":   {[]string{raw("1@example.com", "one"), raw("1@example.com", "one")}, []Email{target, target}, Moved, "", ""},
		"folded another way":     {[]string{folded}, []Email{target}, Moved, "", ""},
		"two ids in the header":  {[]string{twoIDs}, []Email{target}, NotMoved, "different", "one"},
		"two ids, approved":      {[]string{twoIDs}, []Email{{ID: "1@example.com", Folder: "INBOX", Header: ParseHeader([]byte(twoIDs))}}, NotMoved, "different", "one"},
	} {
		t.Run(name, func(t *testing.T) {
			s, a := start(t, imaptest.Options{Caps: both})
			for _, r := range tc.inbox {
				s.Add("INBOX", r)
			}
			for _, r := range move(t, a, tc.emails...) {
				expect(t, r, tc.status, tc.detail)
			}
			contents(t, s, "INBOX", tc.left)
		})
	}
}

func TestFoldersAreMatched(t *testing.T) {
	for name, tc := range map[string]struct {
		delim   string
		folders []string // on the server
		disk    string
		found   string // where the email is, if it must be found
	}{
		"plain":                        {"/", []string{"Bills/2026"}, "Bills/2026", "Bills/2026"},
		"other separator":              {".", []string{"Bills.2026"}, "Bills/2026", "Bills.2026"},
		"accent, UTF-8 on disk":        {"/", []string{"Lan&AOc-amentos"}, "Lançamentos", "Lan&AOc-amentos"},
		"accent, UTF-7 on disk":        {"/", []string{"Lan&AOc-amentos"}, "Lan&AOc-amentos", "Lan&AOc-amentos"},
		"ampersand, decoded":           {"/", []string{"R&-D"}, "R&D", "R&-D"},
		"ampersand, as on the server":  {"/", []string{"R&-D"}, "R&-D", "R&-D"},
		"outside the first plane":      {"/", []string{"&2D3eAA-"}, "\U0001F600", "&2D3eAA-"},
		"accent under a separator":     {".", []string{"A.&AOk-.B"}, "A/é/B", "A.&AOk-.B"},
		"two folders could be the one": {"/", []string{"&AOk-", "&-AOk-"}, "&AOk-", ""},
		"unknown folder":               {"/", []string{"Bills"}, "bills", ""},
		"inbox in another case":        {"/", []string{}, "Inbox", "INBOX"},
	} {
		t.Run(name, func(t *testing.T) {
			s, a := start(t, imaptest.Options{Caps: both, Delim: tc.delim})
			for _, f := range append(tc.folders, "INBOX") {
				s.Add(f, raw("1@example.com", "one"))
			}
			got := move(t, a, email(tc.disk, "1@example.com", "one"))[0]
			if tc.found == "" {
				expect(t, got, NotMoved, "folder")
				contents(t, s, "Trash", "")
				return
			}
			expect(t, got, Moved, "")
			contents(t, s, tc.found, "")
			contents(t, s, "Trash", "one")
		})
	}
}

func TestTrashFolder(t *testing.T) {
	target := email("INBOX", "1@example.com", "one")
	t.Run("already there", func(t *testing.T) {
		s, a := start(t, imaptest.Options{Caps: both})
		s.Add("Trash", raw("1@example.com", "one"))
		expect(t, move(t, a, email("Trash", "1@example.com", "one"))[0], NotMoved, "already in the trash")
		contents(t, s, "Trash", "one")
		if slices.Contains(s.Commands(), "SELECT") {
			t.Error("opened the trash")
		}
	})
	for name, tc := range map[string]struct{ attrs, configured, want string }{
		"by name":              {"", "Lixo/é", "Lixo.&AOk-"},
		"name beats attribute": {`\Trash`, "Lixo/é", "Lixo.&AOk-"},
		"none":                 {"", "", ""},
		"name does not exist":  {`\Trash`, "Nope", ""},
		"two":                  {`\Trash two`, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			cert := smtptest.SelfSigned(t)
			s := imaptest.Start(t, imaptest.Options{Cert: cert, Caps: both, Delim: "."})
			attrs, two := strings.CutSuffix(tc.attrs, " two")
			s.Folder("Trash", attrs)
			s.Folder("Lixo.&AOk-", "")
			if two {
				s.Folder("Trash2", attrs)
			}
			s.Add("INBOX", raw("1@example.com", "one"))
			a := Account{Name: "a", Host: "127.0.0.1", Port: s.Port, ImplicitTLS: true, RootCAs: cert.Pool(),
				Username: imaptest.Username, Password: imaptest.Password, Trash: tc.configured}
			got := move(t, a, target)[0]
			if tc.want == "" {
				expect(t, got, NotMoved, "trash")
				contents(t, s, "INBOX", "one")
				return
			}
			expect(t, got, Moved, "")
			contents(t, s, tc.want, "one")
		})
	}
}

func TestReadOnlyFolder(t *testing.T) {
	s, a := start(t, imaptest.Options{Caps: "UIDPLUS"})
	s.Add("INBOX", raw("1@example.com", "one"))
	s.Folder("INBOX", "").ReadOnly = true
	expect(t, move(t, a, email("INBOX", "1@example.com", "one"))[0], NotMoved, "read-only")
	contents(t, s, "Trash", "")
}

// A UID from before is worthless when the provider renumbers a folder, so none
// is kept: the email is found again by what the user saw.
func TestRenumberedFolder(t *testing.T) {
	s, a := start(t, imaptest.Options{Caps: both})
	for _, n := range []string{"one", "two", "three"} {
		s.Add("INBOX", raw(n+"@example.com", n))
	}
	m := New(a, 2*time.Second)
	expect(t, m.Move(context.Background(), []Email{email("INBOX", "one@example.com", "one")})[0], Moved, "")
	s.Renumber("INBOX")
	expect(t, m.Move(context.Background(), []Email{email("INBOX", "two@example.com", "two")})[0], Moved, "")
	contents(t, s, "INBOX", "three")
	contents(t, s, "Trash", "one, two")
}

func TestOneConnectionAtATime(t *testing.T) {
	s, a := start(t, imaptest.Options{Caps: both})
	m := New(a, 5*time.Second)
	var wg sync.WaitGroup
	for i := range 6 {
		id := fmt.Sprintf("%d@example.com", i)
		s.Add("INBOX", raw(id, "x"))
		wg.Go(func() {
			if r := m.Move(context.Background(), []Email{email("INBOX", id, "x")})[0]; r.Status != Moved {
				t.Errorf("%+v", r)
			}
		})
	}
	wg.Wait()
	if n := s.MostConnections(); n != 1 {
		t.Errorf("%d connections at the same time", n)
	}
}

func TestTLS(t *testing.T) {
	good := smtptest.SelfSigned(t)
	otherName := smtptest.Issued(t, func(c *x509.Certificate) { c.IPAddresses = nil; c.DNSNames = []string{"imap.example.com"} })
	expired := smtptest.Issued(t, func(c *x509.Certificate) { c.NotAfter = time.Now().Add(-time.Minute) })
	for name, tc := range map[string]struct {
		opts   imaptest.Options
		change func(*Account)
		status Status
	}{
		"right certificate":        {imaptest.Options{Cert: good}, func(*Account) {}, Moved},
		"unknown authority":        {imaptest.Options{Cert: good}, func(a *Account) { a.RootCAs = smtptest.SelfSigned(t).Pool() }, NotMoved},
		"unknown, starttls":        {imaptest.Options{Cert: good, StartTLS: true}, func(a *Account) { a.RootCAs = smtptest.SelfSigned(t).Pool() }, NotMoved},
		"starttls not offered":     {imaptest.Options{Cert: good, StartTLS: true, NoTLS: true}, func(*Account) {}, NotMoved},
		"another name":             {imaptest.Options{Cert: otherName}, func(*Account) {}, NotMoved},
		"another name, accepted":   {imaptest.Options{Cert: otherName}, func(a *Account) { a.SkipHostnameCheck = true }, Moved},
		"expired, name not looked": {imaptest.Options{Cert: expired}, func(a *Account) { a.SkipHostnameCheck = true }, NotMoved},
		"wrong password":           {imaptest.Options{Cert: good}, func(a *Account) { a.Password = "hunter2" }, NotMoved},
	} {
		t.Run(name, func(t *testing.T) {
			tc.opts.Caps = both
			s, a := start(t, tc.opts)
			s.Add("INBOX", raw("1@example.com", "one"))
			tc.change(&a)
			got := move(t, a, email("INBOX", "1@example.com", "one"))[0]
			expect(t, got, tc.status, "")
			if strings.Contains(got.Detail, "hunter2") {
				t.Error("the password is in the answer")
			}
			if tc.status != Moved && name != "wrong password" && slices.Contains(s.Commands(), "LOGIN") {
				t.Error("the password was sent")
			}
		})
	}
	t.Run("nobody listens", func(t *testing.T) {
		expect(t, move(t, Account{Host: "127.0.0.1", Port: 1, ImplicitTLS: true}, email("INBOX", "1@example.com", "one"))[0], NotMoved, "connect")
	})
}

func TestFolderOfAFile(t *testing.T) {
	a := Account{Dir: "/mail/a"}
	for path, want := range map[string]string{
		"/mail/a/INBOX/cur/1:2,S":       "INBOX",
		"/mail/a/Bills/2026/new/1":      "Bills/2026",
		"/mail/a/cur/cur/1":             "cur",
		"/mail/a/cur/1":                 "", // the account itself is not a folder
		"/mail/a/INBOX/tmp/1":           "",
		"/mail/a/INBOX/1":               "",
		"/mail/ab/INBOX/cur/1":          "",
		"/mail/a/../b/INBOX/cur/1":      "",
		"/mail/a/INBOX/cur/deeper/file": "",
	} {
		if got, ok := a.Folder(path); got != want || ok != (want != "") {
			t.Errorf("%s: %q, %v", path, got, ok)
		}
	}
}

func TestParseHeader(t *testing.T) {
	h := ParseHeader([]byte("Subject: a\r\n  b\r\nFROM:x@example.com\nmessage-id:\n <1@example.com> \nX: y\nDate: d\n\nSubject: body\n"))
	if h != (Header{MessageID: "<1@example.com>", From: "x@example.com", Subject: "a b", Date: "d"}) || !h.HasID("1@example.com") || h.HasID("2@example.com") || h.HasID("") {
		t.Errorf("%+v", h)
	}
	if h := ParseHeader([]byte("Message-ID: <1@example.com>\nMessage-ID: <1@example.com>\n")); h.HasID("1@example.com") {
		t.Error("accepted two ids")
	}
}
