package nm

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Client runs read-only notmuch queries.
type Client struct {
	R Runner
}

// NewClient wraps a Runner.
func NewClient(r Runner) *Client { return &Client{R: r} }

// Check fails if the index cannot be opened.
func (c *Client) Check(ctx context.Context) error {
	_, err := c.R.Run(ctx, Args("count", nil, "*"))
	return err
}

// Thread is one row of `notmuch search --format=json`.
type Thread struct {
	ID        string   `json:"thread"`
	Timestamp int64    `json:"timestamp"` // newest matching message; 0 without a usable date
	Total     int      `json:"total"`
	Authors   string   `json:"authors"`
	Subject   string   `json:"subject"`
	Tags      []string `json:"tags"`
}

// Cursor marks the last thread of a page. Threads are listed from the newest
// to the oldest, and by id within the same second, so the position is exact
// however many threads share a date.
type Cursor struct {
	Before int64
	After  string
}

func (c Cursor) String() string { return strconv.FormatInt(c.Before, 10) + "." + c.After }

// ParseCursor reverses String.
func ParseCursor(s string) (*Cursor, bool) {
	date, id, _ := strings.Cut(s, ".")
	before, err := strconv.ParseUint(date, 10, 62)
	if err != nil || !ValidThreadID(id) {
		return nil, false
	}
	return &Cursor{int64(before), id}, true
}

// passed reports whether t comes after the cursor.
func (c *Cursor) passed(t Thread) bool {
	return c == nil || t.Timestamp < c.Before || t.Timestamp == c.Before && t.ID > c.After
}

// Page is one page of search results.
type Page struct {
	Threads []Thread
	Next    *Cursor // nil on the last page
}

// Search returns up to pageSize threads after cur, which is nil for the first
// page. A page after the first queries "( q ) and date:..@Before", so it costs
// about the same as any other, unlike --offset, which builds every skipped
// thread. Threads that also match after Before sorted higher, and so were on
// an earlier page.
func (c *Client) Search(ctx context.Context, q string, cur *Cursor, pageSize int) (Page, error) {
	q, err := NormalizeQuery(q)
	if err != nil {
		return Page{}, err
	}
	limited := q
	// One more than the page tells whether there is a next one, and the last
	// row is set aside below.
	fetch := pageSize + 2
	if cur != nil {
		// Mail with no usable date has timestamp 0, which "date:..@B" never
		// matches; it sorts last, so it belongs on the final pages.
		limited = and(q, "( date:..@"+strconv.FormatInt(cur.Before, 10)+" or date:@0..@0 )")
		// Some rows were already shown. Fetch some slack, so that one round is
		// normally enough.
		fetch += pageSize/2 + 1
	}
	for {
		rows, err := c.search(ctx, limited, fetch)
		if err != nil {
			return Page{}, err
		}
		complete := len(rows) < fetch
		if !complete {
			// notmuch does not order threads of the same second by id, so the
			// last second is only usable once all of it has been fetched.
			last := rows[len(rows)-1].Timestamp
			rows = slices.DeleteFunc(rows, func(t Thread) bool { return t.Timestamp == last })
		}
		slices.SortFunc(rows, func(a, b Thread) int {
			return cmp.Or(cmp.Compare(b.Timestamp, a.Timestamp), cmp.Compare(a.ID, b.ID))
		})
		rows, err = c.unseen(ctx, q, cur, rows, pageSize+1)
		if err != nil {
			return Page{}, err
		}
		if len(rows) > pageSize {
			last := rows[pageSize-1]
			return Page{rows[:pageSize], &Cursor{last.Timestamp, last.ID}}, nil
		}
		if complete {
			return Page{Threads: rows}, nil
		}
		fetch *= 4
	}
}

func (c *Client) search(ctx context.Context, q string, limit int) ([]Thread, error) {
	out, err := c.R.Run(ctx, Args("search", []string{"--format=json", "--sort=newest-first", "--limit=" + strconv.Itoa(limit)}, q))
	if err != nil {
		return nil, err
	}
	var ts []Thread
	if err := json.Unmarshal(out, &ts); err != nil {
		return nil, fmt.Errorf("notmuch search: bad JSON: %w", err)
	}
	for _, t := range ts {
		if !ValidThreadID(t.ID) {
			return nil, fmt.Errorf("notmuch search: bad thread id")
		}
	}
	return ts, nil
}

// unseen returns the first n rows that no earlier page showed.
func (c *Client) unseen(ctx context.Context, q string, cur *Cursor, rows []Thread, n int) ([]Thread, error) {
	if cur == nil {
		return rows, nil
	}
	rows = slices.DeleteFunc(rows, func(t Thread) bool { return !cur.passed(t) })
	newer := and(q, "date:@"+strconv.FormatInt(cur.Before+1, 10)+"..")
	var kept []Thread
	// In chunks, because a command line has a maximum length.
	for chunk := range slices.Chunk(rows, 100) {
		ids := make([]string, len(chunk))
		for i, t := range chunk {
			ids[i] = "thread:" + t.ID
		}
		out, err := c.R.Run(ctx, Args("search", []string{"--format=json", "--output=threads"}, newer+" and ( "+strings.Join(ids, " or ")+" )"))
		if err != nil {
			return nil, err
		}
		var shown []string
		if err := json.Unmarshal(out, &shown); err != nil {
			return nil, fmt.Errorf("notmuch search: bad JSON: %w", err)
		}
		for _, t := range chunk {
			if !slices.Contains(shown, t.ID) {
				kept = append(kept, t)
			}
		}
		if len(kept) >= n {
			break
		}
	}
	return kept, nil
}

// and combines a user query with an extra term. notmuch treats "*" as
// match-all only when it is the entire query ("( * )" matches nothing), so
// "*" is dropped rather than wrapped.
func and(q, term string) string {
	if q == "*" {
		return term
	}
	return "( " + q + " ) and " + term
}
