// Package draft keeps prepared emails in memory until they are sent once or
// expire, and limits how many are sent per hour.
package draft

import (
	"crypto/rand"
	"errors"
	"sync"
	"time"

	"github.com/ricardoalcantara/smtp-send-mcp/internal/message"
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
	MaxSendsPerHour int
	MaxPending      int
	MaxPendingBytes int
	Now             func() time.Time
}

type entry struct {
	msg     *message.Message // nil once used or expired
	expires time.Time
	used    bool
	outcome string
}

// Store is safe for concurrent use.
type Store struct {
	opts Options

	mu           sync.Mutex
	entries      map[string]*entry
	pending      int
	pendingBytes int
	sends        []time.Time
}

// New returns an empty store.
func New(opts Options) *Store {
	return &Store{opts: opts, entries: map[string]*entry{}}
}

// now drops the monotonic reading: it stops while the machine is suspended,
// which would keep an id valid for longer than promised.
func (s *Store) now() time.Time { return s.opts.Now().Round(0) }

// Add stores m and returns its single-use id.
func (s *Store) Add(m *message.Message) (id string, expires time.Time, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.sweep(now)
	if s.pending >= s.opts.MaxPending || s.pendingBytes+len(m.Raw) > s.opts.MaxPendingBytes {
		return "", time.Time{}, ErrTooManyPending
	}
	id, expires = rand.Text(), now.Add(s.opts.TTL)
	s.entries[id] = &entry{msg: m, expires: expires}
	s.pending++
	s.pendingBytes += len(m.Raw)
	return id, expires, nil
}

// Take returns the message for id and invalidates the id, so that only one
// caller can ever send it. Every take counts towards the hourly limit, whatever
// the sending attempt leads to.
func (s *Store) Take(id string) (*message.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.sweep(now)
	e, ok := s.entries[id]
	switch {
	case !ok:
		return nil, ErrNotFound
	case e.used:
		return nil, &UsedError{e.outcome}
	case e.msg == nil:
		return nil, ErrExpired
	case len(s.sends) >= s.opts.MaxSendsPerHour:
		return nil, ErrRateLimited
	}
	m := e.msg
	s.release(e)
	e.used = true
	s.sends = append(s.sends, now)
	return m, nil
}

// Finish records how the attempt for a taken id ended.
func (s *Store) Finish(id, outcome string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.entries[id]; ok {
		e.outcome = outcome
	}
}

// Sweep drops the content of expired drafts. It also happens on every call; it
// is exported so that an idle server does not hold on to them.
func (s *Store) Sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweep(s.now())
}

func (s *Store) sweep(now time.Time) {
	for id, e := range s.entries {
		if e.msg != nil && !now.Before(e.expires) {
			s.release(e)
		}
		if !now.Before(e.expires.Add(rememberFor)) {
			delete(s.entries, id)
		}
	}
	recent := s.sends[:0]
	for _, t := range s.sends {
		if now.Sub(t) < rateWindow {
			recent = append(recent, t)
		}
	}
	s.sends = recent
}

func (s *Store) release(e *entry) {
	s.pending--
	s.pendingBytes -= len(e.msg.Raw)
	e.msg = nil
}
