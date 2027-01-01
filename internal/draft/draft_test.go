package draft

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ricardoalcantara/notmuch-mcp/internal/message"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newStore(sends, pending int) (*Store[message.Message], *clock) {
	c := &clock{time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)}
	return New[message.Message](Options{TTL: 30 * time.Minute, MaxPerHour: sends, MaxPending: pending, MaxPendingBytes: 100, Now: c.now}), c
}

func msg(n int) *message.Message { return &message.Message{Raw: make([]byte, n)} }

func add(t *testing.T, s *Store[message.Message]) string {
	t.Helper()
	id, _, err := s.Add(msg(1), 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestTakeOnce(t *testing.T) {
	s, _ := newStore(10, 10)
	m := msg(1)
	id, _, err := s.Add(m, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.Take(id); err != nil || got != m {
		t.Fatalf("first take: %v", err)
	}
	var used *UsedError
	if _, err := s.Take(id); !errors.As(err, &used) || used.Outcome != "" {
		t.Fatalf("second take while sending: %v", err)
	}
	s.Finish(id, "accepted_by_server", 7)
	if _, err := s.Take(id); !errors.As(err, &used) || used.Outcome != "accepted_by_server" || used.Report != 7 {
		t.Fatalf("second take after sending: %v", err)
	}
}

func TestPeek(t *testing.T) {
	s, c := newStore(1, 10)
	m := msg(1)
	id, expires, err := s.Add(m, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if got, until, err := s.Peek(id); err != nil || got != m || until != expires {
			t.Fatalf("%v, %v", until, err)
		}
	}
	if _, err := s.Take(id); err != nil {
		t.Fatalf("peeking used the id: %v", err)
	}
	var used *UsedError
	if _, _, err := s.Peek(id); !errors.As(err, &used) {
		t.Errorf("used: %v", err)
	}
	late := add(t, s)
	c.t = c.t.Add(30 * time.Minute)
	if _, _, err := s.Peek(late); !errors.Is(err, ErrExpired) {
		t.Errorf("expired: %v", err)
	}
	if _, _, err := s.Peek("nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown: %v", err)
	}
}

func TestTakeConcurrently(t *testing.T) {
	s, _ := newStore(1000, 10)
	id := add(t, s)
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			if _, err := s.Take(id); err == nil {
				wins.Add(1)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d callers got the draft", wins.Load())
	}
}

func TestExpiry(t *testing.T) {
	s, c := newStore(10, 10)
	early, late := add(t, s), add(t, s)
	c.t = c.t.Add(30*time.Minute - time.Second)
	if _, err := s.Take(early); err != nil {
		t.Fatalf("just before expiry: %v", err)
	}
	c.t = c.t.Add(time.Second)
	if _, err := s.Take(late); !errors.Is(err, ErrExpired) {
		t.Fatalf("at expiry: %v", err)
	}
}

func TestSweepDropsContent(t *testing.T) {
	s, c := newStore(10, 10)
	id := add(t, s)
	c.t = c.t.Add(time.Hour)
	s.Sweep()
	if s.entries[id].value != nil || s.pending != 0 || s.pendingBytes != 0 {
		t.Error("an expired draft is still in memory")
	}
	c.t = c.t.Add(24 * time.Hour)
	s.Sweep()
	if len(s.entries) != 0 {
		t.Error("old ids are never forgotten")
	}
}

func TestUnknownID(t *testing.T) {
	s, _ := newStore(10, 10)
	if _, err := s.Take("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestSendsPerHour(t *testing.T) {
	s, c := newStore(2, 10)
	for range 2 {
		if _, err := s.Take(add(t, s)); err != nil {
			t.Fatal(err)
		}
	}
	id := add(t, s)
	if _, err := s.Take(id); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("third send: %v", err)
	}
	c.t = c.t.Add(time.Hour)
	id = add(t, s)
	if _, err := s.Take(id); err != nil {
		t.Fatalf("one hour later: %v", err)
	}
}

// A list of emails counts as many times as it has emails.
func TestUnitsPerHour(t *testing.T) {
	s, _ := newStore(10, 10)
	take := func(units int) error {
		id, _, err := s.Add(msg(1), 1, units)
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.Take(id)
		return err
	}
	if err := take(7); err != nil {
		t.Fatal(err)
	}
	if err := take(4); !errors.Is(err, ErrRateLimited) {
		t.Errorf("11 of 10: %v", err)
	}
	if err := take(3); err != nil {
		t.Errorf("10 of 10: %v", err)
	}
	if err := take(1); !errors.Is(err, ErrRateLimited) {
		t.Errorf("11 of 10: %v", err)
	}
}

func TestRateLimitDoesNotBurnTheID(t *testing.T) {
	s, c := newStore(1, 10)
	first := add(t, s)
	c.t = c.t.Add(-50 * time.Minute)
	if _, err := s.Take(first); err != nil {
		t.Fatal(err)
	}
	c.t = c.t.Add(50 * time.Minute)
	id := add(t, s)
	if _, err := s.Take(id); !errors.Is(err, ErrRateLimited) {
		t.Fatal(err)
	}
	c.t = c.t.Add(10 * time.Minute)
	if _, err := s.Take(id); err != nil {
		t.Fatalf("the id was lost: %v", err)
	}
}

func TestPendingLimits(t *testing.T) {
	s, c := newStore(10, 2)
	first := add(t, s)
	add(t, s)
	if _, _, err := s.Add(msg(1), 1, 1); !errors.Is(err, ErrTooManyPending) {
		t.Fatalf("count limit: %v", err)
	}
	if _, err := s.Take(first); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Add(msg(100), 100, 1); !errors.Is(err, ErrTooManyPending) {
		t.Fatalf("byte limit: %v", err)
	}
	c.t = c.t.Add(time.Hour)
	if _, _, err := s.Add(msg(100), 100, 1); err != nil {
		t.Fatalf("after the old drafts expired: %v", err)
	}
}
