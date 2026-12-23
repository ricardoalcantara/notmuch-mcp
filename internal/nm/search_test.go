package nm

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// fakeIndex models threads made of message timestamps. Every message matches
// the base query; the effective query may add "date:..@B". It answers
// the two kinds of search that Search makes like notmuch does.
type fakeIndex struct {
	threads map[string][]int64 // thread id -> message timestamps
	log     [][]string
}

var (
	// notmuch 0.39: "date:..@B" never matches messages with no usable
	// date (timestamp 0); "date:@0..@0" does.
	reBefore     = regexp.MustCompile(`date:\.\.@(\d+)$`)
	reBeforeZero = regexp.MustCompile(`\( date:\.\.@(\d+) or date:@0\.\.@0 \)$`)
	reLimit      = regexp.MustCompile(`^--limit=(\d+)$`)
	reNewer      = regexp.MustCompile(`^(?:\( .* \) and )?date:@(\d+)\.\. and \( (thread:.*) \)$`)
)

func (f *fakeIndex) Run(_ context.Context, args []string) ([]byte, error) {
	f.log = append(f.log, args)
	if args[0] != "search" {
		return nil, fmt.Errorf("fake: unexpected args %q", args)
	}
	if !contains(args, "--output=threads") {
		return f.search(args)
	}
	m := reNewer.FindStringSubmatch(args[len(args)-1])
	if m == nil || args[len(args)-2] != "--" {
		return nil, fmt.Errorf("fake: bad search %q", args)
	}
	from, _ := strconv.ParseInt(m[1], 10, 64)
	ids := []string{}
	for _, term := range strings.Split(m[2], " or ") {
		id := strings.TrimPrefix(term, "thread:")
		if slices.ContainsFunc(f.threads[id], func(ts int64) bool { return ts >= from }) {
			ids = append(ids, id)
		}
	}
	return json.Marshal(ids)
}

func (f *fakeIndex) search(args []string) ([]byte, error) {
	q := args[len(args)-1]
	if args[len(args)-2] != "--" {
		return nil, fmt.Errorf("fake: query not after --: %q", args)
	}
	limit := -1
	for _, a := range args {
		if m := reLimit.FindStringSubmatch(a); m != nil {
			limit, _ = strconv.Atoi(m[1])
		}
	}
	before, zeroOK := int64(1<<62), true
	if m := reBeforeZero.FindStringSubmatch(q); m != nil {
		before, _ = strconv.ParseInt(m[1], 10, 64)
	} else if m := reBefore.FindStringSubmatch(q); m != nil {
		before, _ = strconv.ParseInt(m[1], 10, 64)
		zeroOK = false
	}
	type row struct {
		id     string
		newest int64
	}
	var rows []row
	for id, ms := range f.threads {
		var newest int64 = -1
		for _, ts := range ms {
			if ts <= before && ts > newest && (ts != 0 || zeroOK) {
				newest = ts
			}
		}
		if newest >= 0 {
			rows = append(rows, row{id, newest})
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].newest != rows[j].newest {
			return rows[i].newest > rows[j].newest
		}
		// Like notmuch: any fixed order, unrelated to the id.
		return rows[i].id[15:]+rows[i].id > rows[j].id[15:]+rows[j].id
	})
	if limit >= 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	out := []map[string]any{}
	for _, r := range rows {
		out = append(out, map[string]any{
			"thread": r.id, "timestamp": r.newest, "date_relative": "x", "matched": 1,
			"total": len(f.threads[r.id]), "authors": "A", "subject": "S " + r.id, "tags": []string{"inbox"},
		})
	}
	return json.Marshal(out)
}

func tid(i int) string { return fmt.Sprintf("%016x", i) }

// linear builds n single-message threads with distinct, decreasing timestamps.
func linear(n int) *fakeIndex {
	f := &fakeIndex{threads: map[string][]int64{}}
	for i := 0; i < n; i++ {
		f.threads[tid(i+1)] = []int64{int64(100000 - i*10)}
	}
	return f
}

func TestSearchFirstPageLimit(t *testing.T) {
	f := linear(120)
	c := NewClient(f)
	p, err := c.Search(context.Background(), "", nil, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Threads) != 50 || p.Next == nil {
		t.Fatalf("got %d threads, next=%v", len(p.Threads), p.Next)
	}
	args := f.log[0]
	if !contains(args, "--limit=52") || args[len(args)-1] != "*" || args[len(args)-2] != "--" {
		t.Errorf("args = %q", args)
	}
	if p.Next.Before != p.Threads[49].Timestamp {
		t.Errorf("next.Before = %d, want %d", p.Next.Before, p.Threads[49].Timestamp)
	}
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func TestSearchLastPageNoNext(t *testing.T) {
	c := NewClient(linear(30))
	p, err := c.Search(context.Background(), "*", nil, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Threads) != 30 || p.Next != nil {
		t.Fatalf("got %d threads, next=%v", len(p.Threads), p.Next)
	}
}

// walk pages through every result and returns the thread ids in order.
func walk(t *testing.T, c *Client, pageSize int) []Thread {
	t.Helper()
	var all []Thread
	var cur *Cursor
	for pages := 0; ; pages++ {
		if pages > 1000 {
			t.Fatal("pagination does not terminate")
		}
		p, err := c.Search(context.Background(), "*", cur, pageSize)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, p.Threads...)
		if p.Next == nil {
			return all
		}
		var ok bool
		if cur, ok = ParseCursor(p.Next.String()); !ok {
			t.Fatalf("cursor %q does not parse", p.Next)
		}
	}
}

func TestKeysetNoDuplicatesAcrossBoundary(t *testing.T) {
	f := linear(130)
	// Threads 48..52 share one second, straddling the 50-thread page boundary.
	for i := 47; i <= 52; i++ {
		f.threads[tid(i+1)] = []int64{100000 - 47*10}
	}
	// Threads spanning boundaries: newest message near the top, an older one far below.
	f.threads[tid(3)] = append(f.threads[tid(3)], 100000-60*10, 100000-110*10)
	f.threads[tid(20)] = append(f.threads[tid(20)], 100000-47*10) // also at the tie second
	f.threads[tid(70)] = append(f.threads[tid(70)], 100000-125*10)

	for _, size := range []int{50, 7, 1} {
		all := walk(t, NewClient(f), size)
		seen := map[string]bool{}
		for i, th := range all {
			if seen[th.ID] {
				t.Fatalf("page size %d: thread %s shown twice", size, th.ID)
			}
			seen[th.ID] = true
			if i > 0 && th.Timestamp > all[i-1].Timestamp {
				t.Fatalf("page size %d: not newest-first at %d", size, i)
			}
		}
		if len(all) != 130 {
			t.Fatalf("page size %d: got %d threads, want 130", size, len(all))
		}
	}
}

func TestSearchManyTiesLargerThanPage(t *testing.T) {
	f := &fakeIndex{threads: map[string][]int64{}}
	for i := 0; i < 25; i++ {
		f.threads[tid(i+1)] = []int64{5000} // 25 threads in the same second
	}
	for i := 25; i < 40; i++ {
		f.threads[tid(i+1)] = []int64{int64(4000 - i)}
	}
	all := walk(t, NewClient(f), 10)
	if len(all) != 40 {
		t.Fatalf("got %d, want 40", len(all))
	}
}

func TestEmptyQueryIsStar(t *testing.T) {
	f := linear(1)
	c := NewClient(f)
	if _, err := c.Search(context.Background(), "  ", nil, 50); err != nil {
		t.Fatal(err)
	}
	if q := f.log[0][len(f.log[0])-1]; q != "*" {
		t.Errorf("query = %q", q)
	}
}

func TestSearchCursorQueryWrapsUserQuery(t *testing.T) {
	f := linear(5)
	c := NewClient(f)
	if _, err := c.Search(context.Background(), "-foo or bar", &Cursor{Before: 99990}, 50); err != nil {
		t.Fatal(err)
	}
	if q := f.log[0][len(f.log[0])-1]; q != "( -foo or bar ) and ( date:..@99990 or date:@0..@0 )" {
		t.Errorf("query = %q", q)
	}
}

// notmuch only treats "*" as match-all when it is the whole query:
// "( * )" matches nothing, so the cursor query must not wrap it.
func TestSearchStarCursorNotWrapped(t *testing.T) {
	f := linear(5)
	c := NewClient(f)
	if _, err := c.Search(context.Background(), "*", &Cursor{Before: 99990}, 50); err != nil {
		t.Fatal(err)
	}
	for _, args := range f.log {
		if strings.Contains(strings.Join(args, " "), "( * )") {
			t.Fatalf("args contain ( * ): %q", args)
		}
	}
	if q := f.log[0][len(f.log[0])-1]; q != "( date:..@99990 or date:@0..@0 )" {
		t.Errorf("query = %q", q)
	}
}

// A few threads that span the page boundary must not force a second
// search round: cursor pages fetch some slack up front.
func TestCursorPageSingleRoundWithFewDrops(t *testing.T) {
	f := linear(200)
	for i := 60; i < 65; i++ { // five threads with a newer message above the boundary
		f.threads[tid(i)] = append(f.threads[tid(i)], 100000-5*10)
	}
	c := NewClient(f)
	if _, err := c.Search(context.Background(), "*", &Cursor{Before: 100000 - 50*10}, 50); err != nil {
		t.Fatal(err)
	}
	searches := 0
	for _, a := range f.log {
		if !contains(a, "--output=threads") {
			searches++
		}
	}
	if searches != 1 {
		t.Errorf("search rounds = %d, want 1", searches)
	}
}

// Mail with no usable Date has timestamp 0 and sorts last. It must still be
// listed on later pages, and a page ending on it must not loop to page 1.
func TestKeysetZeroTimestampThreads(t *testing.T) {
	f := linear(23)
	for i := 0; i < 9; i++ {
		f.threads[tid(1000+i)] = []int64{0}
	}
	f.threads[tid(2000)] = []int64{0, 100000 - 5*10} // dated reply to undated mail

	for _, size := range []int{10, 4, 1} {
		all := walk(t, NewClient(f), size)
		got := map[string]int{}
		for _, th := range all {
			got[th.ID]++
		}
		for id := range f.threads {
			if got[id] != 1 {
				t.Errorf("size %d: thread %s shown %d times", size, id, got[id])
			}
		}
		if len(all) != len(f.threads) {
			t.Errorf("size %d: %d rows, want %d", size, len(all), len(f.threads))
		}
	}
}

// Mail without a date all shares timestamp 0, and a mailbox can have a lot.
func TestHundredsOfTies(t *testing.T) {
	f := linear(10)
	for i := range 700 {
		f.threads[tid(1000+i)] = []int64{0}
	}
	seen := map[string]bool{}
	for _, th := range walk(t, NewClient(f), 50) {
		if seen[th.ID] {
			t.Fatalf("thread %s shown twice", th.ID)
		}
		seen[th.ID] = true
	}
	if len(seen) != 710 {
		t.Errorf("%d threads, want 710", len(seen))
	}
}

func TestParseCursor(t *testing.T) {
	for _, bad := range []string{"", "1", "1.", ".0000000000000001", "-1.0000000000000001", "+1.0000000000000001",
		"1.0000000000000001 or *", "1 or.0000000000000001", "99999999999999999999.0000000000000001"} {
		if c, ok := ParseCursor(bad); ok {
			t.Errorf("%q accepted: %v", bad, c)
		}
	}
}
