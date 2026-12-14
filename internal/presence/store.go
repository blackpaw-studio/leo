// Package presence tracks which clients are at the keyboard. A Mac running
// Leo claims presence with a short-lived heartbeat; while any claim is
// unexpired the daemon holds iOS pushes, since the Mac shows the alert
// itself. State is in memory only: a daemon restart clears it, and a Mac
// that stops heartbeating simply expires.
package presence

import (
	"errors"
	"regexp"
	"sort"
	"sync"
	"time"
)

// PlatformMac is the only platform that may claim presence.
const PlatformMac = "mac"

// Limits on what a client may claim.
const (
	// MinTTL and MaxTTL clamp a requested TTL.
	MinTTL = 30 * time.Second
	MaxTTL = 600 * time.Second
	// MaxEntries caps live entries so a buggy client cannot grow the map.
	MaxEntries = 64
)

// Typed errors, so transports can map each to a status and code.
var (
	ErrInvalidClientID = errors.New("client_id must match [A-Za-z0-9._-]{1,128}")
	ErrInvalidPlatform = errors.New(`platform must be "mac"`)
	ErrInvalidTTL      = errors.New("ttl_s must be positive")
	ErrTooMany         = errors.New("too many presence clients")
)

var clientIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// Entry is one live presence claim.
type Entry struct {
	ClientID  string    `json:"client_id"`
	Platform  string    `json:"platform"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Store is a concurrency-safe in-memory set of presence claims.
type Store struct {
	now func() time.Time

	mu      sync.Mutex
	entries map[string]Entry
}

// Option configures a Store.
type Option func(*Store)

// WithClock sets the clock expiry is measured against.
func WithClock(now func() time.Time) Option {
	return func(s *Store) { s.now = now }
}

// New returns an empty Store.
func New(opts ...Option) *Store {
	s := &Store{now: time.Now, entries: make(map[string]Entry)}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Put creates or refreshes clientID's claim, expiring ttl (clamped to
// [MinTTL, MaxTTL]) from now. A refresh always succeeds; a new id past
// MaxEntries live claims is refused with ErrTooMany.
func (s *Store) Put(clientID, platform string, ttl time.Duration) error {
	if !clientIDPattern.MatchString(clientID) {
		return ErrInvalidClientID
	}
	if platform != PlatformMac {
		return ErrInvalidPlatform
	}
	if ttl <= 0 {
		return ErrInvalidTTL
	}
	ttl = min(max(ttl, MinTTL), MaxTTL)

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.pruneLocked(now)
	if _, refresh := s.entries[clientID]; !refresh && len(s.entries) >= MaxEntries {
		return ErrTooMany
	}
	s.entries[clientID] = Entry{ClientID: clientID, Platform: platform, ExpiresAt: now.Add(ttl)}
	return nil
}

// Delete drops clientID's claim. Unknown ids are a no-op.
func (s *Store) Delete(clientID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.entries, clientID)
}

// Active reports whether any claim is unexpired.
func (s *Store) Active() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(s.now())
	return len(s.entries) > 0
}

// List returns the unexpired claims, sorted by client id.
func (s *Store) List() []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(s.now())
	out := make([]Entry, 0, len(s.entries))
	for _, e := range s.entries {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ClientID < out[j].ClientID })
	return out
}

// pruneLocked drops expired claims. The caller holds s.mu.
func (s *Store) pruneLocked(now time.Time) {
	for id, e := range s.entries {
		if !now.Before(e.ExpiresAt) {
			delete(s.entries, id)
		}
	}
}
