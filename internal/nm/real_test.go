package nm

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ricardoalcantara/notmuch-mcp/internal/nmtest"
)

func realClient(s *nmtest.Store) *Client { return NewClient(NewCLI(s.Bin, s.Config, 4)) }

// Every page size must list each thread exactly once, newest first, with
// hundreds of undated messages, many in the same second, and threads whose
// messages are spread over several pages.
func TestRealPagination(t *testing.T) {
	t.Parallel()
	s := nmtest.New(t)
	at := func(minutes int) time.Time { return nmtest.Epoch.Add(time.Duration(minutes) * time.Minute) }
	want := 0
	for i := range 90 {
		s.Write(nmtest.Mail{ID: fmt.Sprintf("dated-%d@example.com", i), Subject: "dated", Date: at(i)})
		want++
	}
	for i := range 60 {
		s.Write(nmtest.Mail{ID: fmt.Sprintf("tie-%d@example.com", i), Subject: "tie", Date: at(45)})
		want++
	}
	for i := range 230 {
		s.Write(nmtest.Mail{ID: fmt.Sprintf("undated-%d@example.com", i), Subject: "undated"})
		want++
	}
	for i := range 12 {
		first := fmt.Sprintf("spread-%d-0@example.com", i)
		s.Write(nmtest.Mail{ID: first, Subject: "spread", Date: at(i)})
		for j := 1; j < 4; j++ {
			m := nmtest.Mail{ID: fmt.Sprintf("spread-%d-%d@example.com", i, j), Subject: "Re: spread", Date: at(i + 25*j), ReplyTo: first}
			if i%4 == 0 && j == 1 {
				m.Date = time.Time{}
			}
			s.Write(m)
		}
		want++
	}
	s.Index()
	c := realClient(s)
	for _, q := range []string{"*", "from:ana", "not tag:none", "tag:none or from:ana", "--nothing or from:ana"} {
		t.Run(q, func(t *testing.T) {
			t.Parallel()
			for _, size := range []int{50, 13, 7} {
				seen := map[string]bool{}
				last := int64(1) << 62
				var cur *Cursor
				for {
					p, err := c.Search(context.Background(), q, cur, size)
					if err != nil {
						t.Fatal(err)
					}
					if p.Next != nil && len(p.Threads) != size {
						t.Fatalf("size %d: a page has %d threads", size, len(p.Threads))
					}
					for _, th := range p.Threads {
						if seen[th.ID] {
							t.Fatalf("size %d: %s shown twice", size, th.ID)
						}
						if th.Timestamp > last {
							t.Fatalf("size %d: order broken at %s", size, th.ID)
						}
						seen[th.ID], last = true, th.Timestamp
					}
					if cur = p.Next; cur == nil {
						break
					}
				}
				if len(seen) != want {
					t.Errorf("size %d: %d threads, want %d", size, len(seen), want)
				}
			}
		})
	}
}

func TestRealQueries(t *testing.T) {
	t.Parallel()
	s := nmtest.New(t)
	s.Write(nmtest.Mail{ID: "a@example.com", Subject: "=?utf-8?q?Relat=C3=B3rio_de_a=C3=A7=C3=A3o?=", Date: nmtest.Epoch, Body: "coração\n"})
	s.Write(nmtest.Mail{ID: `b"c d@example.com`, Subject: "other", Date: nmtest.Epoch.Add(time.Hour), Body: "format=raw\n"})
	s.Index()
	c := realClient(s)
	ctx := context.Background()
	for q, want := range map[string]int{
		"*": 2, "": 2, "relatório": 1, "subject:ação": 1, "coração": 1, `"relatório de ação"`: 1, "from:ana@example.com": 2,
		"date:2026-03-01..2026-03-01": 2, "date:2027..": 0, "tag:inbox and subject:other": 1, "nothinglikethis": 0,
	} {
		p, err := c.Search(ctx, q, nil, 50)
		if err != nil || len(p.Threads) != want {
			t.Errorf("%q: %d threads, %v; want %d", q, len(p.Threads), err, want)
		}
	}
	// Read as options, these would print a version, raw text or an error.
	for _, q := range []string{"--version", "--format=raw", "--output=files", "--", "-x", "--help"} {
		if _, err := c.Search(ctx, q, nil, 50); err != nil {
			t.Errorf("%q: %v", q, err)
		}
	}
	for _, q := range []string{"foo AND", "date:whenever..", "thread:{", "from:/[/"} {
		if _, err := c.Search(ctx, q, nil, 50); !errors.Is(err, ErrBadQuery) {
			t.Errorf("%q: %v", q, err)
		}
	}

	m, err := c.ShowMessage(ctx, `b"c d@example.com`)
	if errors.Is(err, ErrNotFound) {
		// notmuch may drop the space of an invalid id; use the id it gives.
		p, _ := c.Search(ctx, "subject:other", nil, 1)
		ids, _ := c.MessageIDs(ctx, p.Threads[0].ID)
		m, err = c.ShowMessage(ctx, ids[0])
	}
	if err != nil || m.Headers["Subject"] != "other" {
		t.Errorf("id with a quote: %+v, %v", m, err)
	}
	if _, err := c.ShowMessage(ctx, "missing@example.com"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing message: %v", err)
	}
	if _, err := c.MessageIDs(ctx, "00000000000000ff"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing thread: %v", err)
	}
}

func TestRealExcludedTags(t *testing.T) {
	t.Parallel()
	s := nmtest.New(t)
	s.Write(nmtest.Mail{ID: "a@example.com", Subject: "a", Date: nmtest.Epoch})
	s.Write(nmtest.Mail{ID: "b@example.com", Subject: "b", Date: nmtest.Epoch.Add(time.Hour), ReplyTo: "a@example.com"})
	s.Index()
	s.Run("tag", "+spam", "--", "id:b@example.com")
	s.Configure("spam")
	c := realClient(s)
	p, err := c.Search(context.Background(), "subject:b", nil, 50)
	if err != nil || len(p.Threads) != 0 {
		t.Errorf("hidden message found: %+v, %v", p, err)
	}
	p, err = c.Search(context.Background(), "subject:a", nil, 50)
	if err != nil || len(p.Threads) != 1 {
		t.Fatalf("%+v, %v", p, err)
	}
	ids, err := c.MessageIDs(context.Background(), p.Threads[0].ID)
	if err != nil || !slices.Equal(ids, []string{"a@example.com", "b@example.com"}) {
		t.Errorf("ids = %q, %v", ids, err)
	}
	if _, err := c.ShowMessage(context.Background(), "b@example.com"); err != nil {
		t.Errorf("by id: %v", err)
	}
}

func TestRealMissingFile(t *testing.T) {
	t.Parallel()
	s := nmtest.New(t)
	path := s.Write(nmtest.Mail{ID: "a@example.com", Subject: "a", Date: nmtest.Epoch})
	s.Index()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := realClient(s).ShowMessage(context.Background(), "a@example.com"); !errors.Is(err, ErrFileGone) {
		t.Errorf("err = %v", err)
	}
}

func TestRealNoIndex(t *testing.T) {
	t.Parallel()
	s := nmtest.New(t)
	var failure *ExecError
	if err := realClient(s).Check(context.Background()); !errors.As(err, &failure) || !strings.Contains(failure.Stderr, "database") {
		t.Errorf("err = %v", err)
	}
	s.Index()
	if err := realClient(s).Check(context.Background()); err != nil {
		t.Errorf("empty index: %v", err)
	}
}

func snapshot(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		fmt.Fprintln(&b, path, info.Mode(), info.Size(), info.ModTime().UnixNano())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestRealReadOnly(t *testing.T) {
	t.Parallel()
	s := nmtest.New(t)
	s.Write(nmtest.Mail{ID: "a@example.com", Subject: "a", Date: nmtest.Epoch, Body: "hello\n"})
	s.Index()
	chmod := func(file, dir os.FileMode) {
		filepath.WalkDir(s.Dir, func(path string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				return os.Chmod(path, dir)
			}
			return os.Chmod(path, file)
		})
	}
	chmod(0o444, 0o555)
	t.Cleanup(func() { chmod(0o644, 0o755) })
	before := snapshot(t, s.Dir)
	c := realClient(s)
	p, err := c.Search(context.Background(), "hello", nil, 50)
	if err != nil || len(p.Threads) != 1 {
		t.Fatalf("%+v, %v", p, err)
	}
	if _, err := c.MessageIDs(context.Background(), p.Threads[0].ID); err != nil {
		t.Error(err)
	}
	if _, err := c.ShowMessage(context.Background(), "a@example.com"); err != nil {
		t.Error(err)
	}
	if after := snapshot(t, s.Dir); after != before {
		t.Errorf("the store changed:\n%s\n%s", before, after)
	}
}

// While another process writes the index, a read gives the right answer or
// says that the index is busy, and never a partial answer.
func TestRealBusyIndex(t *testing.T) {
	t.Parallel()
	s := nmtest.New(t)
	const n = 300
	for i := range n {
		s.Write(nmtest.Mail{ID: fmt.Sprintf("m-%d@example.com", i), Subject: "x", Date: nmtest.Epoch.Add(time.Duration(i) * time.Minute)})
	}
	s.Index()
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				// What a synchronization does: new mail, then tags.
				s.Write(nmtest.Mail{ID: fmt.Sprintf("new-%d@example.com", i), Subject: "x", Date: nmtest.Epoch.Add(time.Duration(n+i) * time.Minute)})
				s.Index()
				s.Run("tag", "+a", "-inbox", "--", "tag:inbox and id:new-"+strconv.Itoa(i)+"@example.com")
			}
		}
	}()
	defer func() { close(stop); <-stopped }()
	cli := NewCLI(s.Bin, s.Config, 4)
	cli.RetryDelay = time.Millisecond
	c := NewClient(cli)
	good, busy := 0, 0
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		p, err := c.Search(context.Background(), "*", nil, n)
		switch {
		case errors.Is(err, ErrBusy):
			busy++
		case err != nil:
			t.Fatal(err)
		case len(p.Threads) != n:
			t.Fatalf("%d threads, want %d", len(p.Threads), n)
		default:
			good++
		}
	}
	t.Logf("%d good, %d busy", good, busy)
	if good == 0 {
		t.Error("no search succeeded")
	}
}

// Two files with the same Message-ID are one message for notmuch.
func TestRealCopies(t *testing.T) {
	s := nmtest.New(t)
	first := s.AddTo("one/INBOX", "From: ana@example.com\nSubject: =?utf-8?q?Ol=C3=A1?=\nMessage-ID: <same@example.com>\n\nSubject: body\n")
	second := s.AddTo("two/A b", "From: eve@example.com\r\nSubject: other\r\nMessage-ID: <same@example.com>\r\n\r\nbody\r\n\n")
	s.Index()
	c := NewClient(NewCLI(s.Bin, s.Config, 1))
	ctx := context.Background()
	files, err := c.Files(ctx, "same@example.com")
	if err != nil || len(files) != 2 || !slices.Contains(files, first) || !slices.Contains(files, second) {
		t.Fatalf("%q, %v", files, err)
	}
	for i, f := range files {
		subject, raw := "Olá", "From: ana@example.com\nSubject: =?utf-8?q?Ol=C3=A1?=\nMessage-ID: <same@example.com>\n"
		if f == second {
			subject, raw = "other", "From: eve@example.com\r\nSubject: other\r\nMessage-ID: <same@example.com>\r\n"
		}
		h, err := c.CopyHeaders(ctx, "same@example.com", i+1)
		if err != nil || h["Subject"] != subject {
			t.Errorf("%s: %v, %v", f, h, err)
		}
		if got, err := c.RawHeader(ctx, "same@example.com", i+1); err != nil || string(got) != raw {
			t.Errorf("%s: %q, %v", f, got, err)
		}
	}
	os.Remove(files[1])
	if _, err := c.CopyHeaders(ctx, "same@example.com", 2); !errors.Is(err, ErrFileGone) {
		t.Errorf("missing file: %v", err)
	}
	if _, err := c.RawHeader(ctx, "same@example.com", 2); !errors.Is(err, ErrFileGone) {
		t.Errorf("missing file: %v", err)
	}
	if _, err := c.Files(ctx, "none@example.com"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown id: %v", err)
	}
}

// A query chooses messages, and not the rest of their threads.
func TestRealMatching(t *testing.T) {
	s := nmtest.New(t)
	for i, m := range []nmtest.Mail{
		{ID: "pr@example.com", Subject: "[a/b] Fix login (PR #123)"},
		{ID: "encoded@example.com", Subject: "=?utf-8?q?Corre=C3=A7=C3=A3o_=28PR_=238=29?="},
		{ID: "reply@example.com", Subject: "Re: [a/b] Fix login (PR #123)", ReplyTo: "pr@example.com"},
		{ID: "failed@example.com", Subject: "[a/b] PR run failed: CI", ReplyTo: "pr@example.com"},
		{ID: "bare@example.com", Subject: "[a/b] about PR #9"},
		{ID: "issue@example.com", Subject: "[a/b] Crash (Issue #7)"},
		{ID: "alert@example.com", Subject: "[a/b] Security alert"},
	} {
		m.Date = nmtest.Epoch.Add(time.Duration(i) * time.Minute)
		s.Write(m)
	}
	s.Index()
	c := realClient(s)
	for q, want := range map[string]string{
		`subject:"/[(]PR #[0-9]+[)]/"`:                           "reply@example.com encoded@example.com pr@example.com",
		`from:ana@example.com and subject:"/[(]PR #[0-9]+[)]$/"`: "reply@example.com encoded@example.com pr@example.com",
		`subject:"/[(]PR #[0-9]+[)]/" and not subject:"/^Re:/"`:  "encoded@example.com pr@example.com",
		`from:nobody@example.com`:                                "",
		`--output=files`:                                         "",
	} {
		got, err := c.Matching(context.Background(), q)
		if err != nil || strings.Join(got, " ") != want {
			t.Errorf("%s: %q, %v", q, got, err)
		}
	}
	for _, q := range []string{"", "  ", "a\nb", `subject:"/[/"`, `subject:"`} {
		if got, err := c.Matching(context.Background(), q); !errors.Is(err, ErrBadQuery) {
			t.Errorf("%q: %q, %v", q, got, err)
		}
	}
}

func TestRealSummaries(t *testing.T) {
	s := nmtest.New(t)
	s.Configure("spam")
	var ids []string
	var gone []string
	for i := range 2*maxSummaries + 30 {
		id := fmt.Sprintf("%d\"q@example.com", i)
		path := s.Write(nmtest.Mail{ID: id, Subject: fmt.Sprintf("n %d", i), Date: nmtest.Epoch})
		if i%150 == 7 {
			gone = append(gone, path)
		}
		ids = append(ids, id)
	}
	second := s.AddTo("other", "From: eve@example.com\nSubject: other\nMessage-ID: <0\"q@example.com>\n\nx\n")
	s.Index()
	s.Run("tag", "+spam", "--", "subject:5")
	for _, path := range gone {
		os.Remove(path)
	}
	c := realClient(s)
	got, err := c.Summaries(context.Background(), append([]string{"none@example.com"}, ids...))
	if err != nil || len(got) != len(ids) {
		t.Fatalf("%d of %d, %v", len(got), len(ids), err)
	}
	for i, id := range ids {
		files, err := c.Files(context.Background(), id)
		if err != nil || !slices.Equal(files, got[id].Files) {
			t.Fatalf("%s: %q, %q, %v", id, got[id].Files, files, err)
		}
		if h := got[id].Headers; i%150 == 7 && h != nil || i%150 != 7 && i > 0 && h["Subject"] != fmt.Sprintf("n %d", i) {
			t.Errorf("%s: %v", id, h)
		}
	}
	if !slices.Contains(got[ids[0]].Files, second) {
		t.Errorf("copies: %q", got[ids[0]].Files)
	}
	if got, err := c.Summaries(context.Background(), []string{"a\nb"}); err != nil || len(got) != 0 {
		t.Errorf("bad id: %v, %v", got, err)
	}
}

// Ids may be long, and a command line has a limit. notmuch replaces the ones that
// are longer than about 150 bytes.
func TestRealLongSummaries(t *testing.T) {
	s := nmtest.New(t)
	var ids []string
	for i := range 2 * maxSummaries {
		id := fmt.Sprintf("%d-%s@example.com", i, strings.Repeat("x", 100))
		s.Write(nmtest.Mail{ID: id, Date: nmtest.Epoch})
		ids = append(ids, id)
	}
	s.Index()
	known := len(ids)
	for i := range 2 * maxSummaries {
		ids = append(ids, fmt.Sprintf("%d-%s@example.com", i, strings.Repeat("y", 900)))
	}
	if got, err := realClient(s).Summaries(context.Background(), ids); err != nil || len(got) != known {
		t.Errorf("%d, %v", len(got), err)
	}
}
