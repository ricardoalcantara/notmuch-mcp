// Package draft keeps what was prepared (an email to send, or a list of emails
// to remove) in memory until it is used once or expires, and limits
// how much is used per hour.
package draft

import (
	"crypto/rand"
	"errors"
	"sync"
	"time"
)

var (
	ErrNotFound       = errors.New("there is no prepared email with this id; prepare it again and ask for a new approval")
	ErrExpired        = errors.New("this id has expired; prepare the email again and ask for a new approval")
	ErrRateLimited    = errors.New("the hourly sending limit was reached; nothing was sent and the id is still valid until it expires")
	ErrTooManyPending = errors.New("too many prepared emails are waiting; send one or wait for them to expire")
)

// UsedError reports an id that was already taken.
type UsedError struct {
	Outcome string // empty while the email is still being sent
	Report  any    // as given to Finish
}

func (e *UsedError) Error() string {
	if e.Outcome == "" {
		return "this id was already used and that attempt has not finished; nothing new was sent"
	}
	return "this id was already used and that attempt ended as " + e.Outcome + "; nothing new was sent"
}

const (
	rateWindow = time.Hour
	// An id is remembered for a while after it expires, only to explain what
	// happened to it.
	rememberFor = 6 * time.Hour
)

// Options configures a Store.
type Options struct {
	TTL             time.Duration
	MaxPerHour      int // units taken in any hour
	MaxPending      int
	MaxPendingBytes int
	Now             func() time.Time
}

type entry[T any] struct {
	value   *T // nil once used or expired
	bytes   int
	units   int
	expires time.Time
	used    bool
	outcome string
	report  any
}

// Store is safe for concurrent use.
type Store[T any] struct {
	opts Options

	mu           sync.Mutex
	entries      map[string]*entry[T]
	pending      int
	pendingBytes int
	taken        []time.Time // one per unit
}

// New returns an empty store.
func New[T any](opts Options) *Store[T] {
	return &Store[T]{opts: opts, entries: map[string]*entry[T]{}}
}

// now drops the monotonic reading: it stops while the machine is suspended,
// which would keep an id valid for longer than promised.
func (s *Store[T]) now() time.Time { return s.opts.Now().Round(0) }

// Add stores v and returns its single-use id. Bytes is what it takes in memory,
// and units what it takes from the hourly limit once it is used.
func (s *Store[T]) Add(v *T, bytes, units int) (id string, expires time.Time, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.sweep(now)
	if s.pending >= s.opts.MaxPending || s.pendingBytes+bytes > s.opts.MaxPendingBytes {
		return "", time.Time{}, ErrTooManyPending
	}
	id, expires = rand.Text(), now.Add(s.opts.TTL)
	s.entries[id] = &entry[T]{value: v, bytes: bytes, units: units, expires: expires}
	s.pending++
	s.pendingBytes += bytes
	return id, expires, nil
}

// waiting returns the entry of an id that can still be used.
func (s *Store[T]) waiting(id string, now time.Time) (*entry[T], error) {
	s.sweep(now)
	e, ok := s.entries[id]
	switch {
	case !ok:
		return nil, ErrNotFound
	case e.used:
		return nil, &UsedError{e.outcome, e.report}
	case e.value == nil:
		return nil, ErrExpired
	}
	return e, nil
}

// Peek returns what is stored under id, without using the id. The caller must
// not change it.
func (s *Store[T]) Peek(id string) (*T, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, err := s.waiting(id, s.now())
	if err != nil {
		return nil, time.Time{}, err
	}
	return e.value, e.expires, nil
}

// Take returns what was stored under id and invalidates the id, so that only
// one caller can ever use it. Every take counts towards the hourly limit,
// whatever the attempt leads to.
func (s *Store[T]) Take(id string) (*T, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	e, err := s.waiting(id, now)
	if err != nil {
		return nil, err
	}
	if len(s.taken)+e.units > s.opts.MaxPerHour {
		return nil, ErrRateLimited
	}
	v := e.value
	s.release(e)
	e.used = true
	for range e.units {
		s.taken = append(s.taken, now)
	}
	return v, nil
}

// Finish records how the attempt for a taken id ended. The report, if any, is
// for whoever tries to use the id again.
func (s *Store[T]) Finish(id, outcome string, report any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.entries[id]; ok {
		e.outcome, e.report = outcome, report
	}
}

// Sweep drops the content of expired drafts. It also happens on every call; it
// is exported so that an idle server does not hold on to them.
func (s *Store[T]) Sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweep(s.now())
}

func (s *Store[T]) sweep(now time.Time) {
	for id, e := range s.entries {
		if e.value != nil && !now.Before(e.expires) {
			s.release(e)
		}
		if !now.Before(e.expires.Add(rememberFor)) {
			delete(s.entries, id)
		}
	}
	recent := s.taken[:0]
	for _, t := range s.taken {
		if now.Sub(t) < rateWindow {
			recent = append(recent, t)
		}
	}
	s.taken = recent
}

func (s *Store[T]) release(e *entry[T]) {
	s.pending--
	s.pendingBytes -= e.bytes
	e.value = nil
}
