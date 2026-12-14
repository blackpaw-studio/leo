package presence

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newTestStore() (*Store, *fakeClock) {
	c := &fakeClock{t: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)}
	return New(WithClock(c.now)), c
}

func TestPutMakesActiveUntilTTLPasses(t *testing.T) {
	s, c := newTestStore()
	if s.Active() {
		t.Fatal("empty store must not be active")
	}
	if err := s.Put("mac-1", PlatformMac, 150*time.Second); err != nil {
		t.Fatal(err)
	}
	if !s.Active() {
		t.Fatal("want active after Put")
	}
	c.advance(149 * time.Second)
	if !s.Active() {
		t.Fatal("want active just before expiry")
	}
	c.advance(time.Second)
	if s.Active() {
		t.Fatal("want inactive once the TTL has passed")
	}
	if got := s.List(); len(got) != 0 {
		t.Fatalf("expired entries must not list, got %v", got)
	}
}

func TestRefreshExtendsExpiry(t *testing.T) {
	s, c := newTestStore()
	_ = s.Put("mac-1", PlatformMac, 60*time.Second)
	c.advance(50 * time.Second)
	_ = s.Put("mac-1", PlatformMac, 60*time.Second)
	c.advance(50 * time.Second)
	if !s.Active() {
		t.Fatal("refresh should have extended the entry")
	}
	got := s.List()
	if len(got) != 1 || !got[0].ExpiresAt.Equal(c.now().Add(10*time.Second)) {
		t.Fatalf("List = %+v", got)
	}
}

func TestDeleteIsIdempotent(t *testing.T) {
	s, _ := newTestStore()
	_ = s.Put("mac-1", PlatformMac, time.Minute)
	s.Delete("mac-1")
	s.Delete("mac-1")
	s.Delete("never-seen")
	if s.Active() {
		t.Fatal("deleted entry must not hold")
	}
}

func TestTTLIsClamped(t *testing.T) {
	s, c := newTestStore()
	_ = s.Put("short", PlatformMac, time.Second)
	_ = s.Put("long", PlatformMac, 24*time.Hour)
	got := map[string]time.Time{}
	for _, e := range s.List() {
		got[e.ClientID] = e.ExpiresAt
	}
	if want := c.now().Add(MinTTL); !got["short"].Equal(want) {
		t.Errorf("short expires %v, want %v", got["short"], want)
	}
	if want := c.now().Add(MaxTTL); !got["long"].Equal(want) {
		t.Errorf("long expires %v, want %v", got["long"], want)
	}
}

func TestPutRejectsBadInput(t *testing.T) {
	s, _ := newTestStore()
	for name, tc := range map[string]struct {
		id, platform string
		ttl          time.Duration
		want         error
	}{
		"empty id":       {"", PlatformMac, time.Minute, ErrInvalidClientID},
		"slash in id":    {"a/b", PlatformMac, time.Minute, ErrInvalidClientID},
		"space in id":    {"a b", PlatformMac, time.Minute, ErrInvalidClientID},
		"long id":        {strings.Repeat("a", 129), PlatformMac, time.Minute, ErrInvalidClientID},
		"ios platform":   {"x", "ios", time.Minute, ErrInvalidPlatform},
		"empty platform": {"x", "", time.Minute, ErrInvalidPlatform},
		"zero ttl":       {"x", PlatformMac, 0, ErrInvalidTTL},
		"negative ttl":   {"x", PlatformMac, -time.Second, ErrInvalidTTL},
	} {
		t.Run(name, func(t *testing.T) {
			if err := s.Put(tc.id, tc.platform, tc.ttl); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
	if s.Active() {
		t.Fatal("rejected puts must not create entries")
	}
}

func TestCapHoldsButRefreshesPass(t *testing.T) {
	s, c := newTestStore()
	for i := 0; i < MaxEntries; i++ {
		if err := s.Put(fmt.Sprintf("c%d", i), PlatformMac, time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Put("overflow", PlatformMac, time.Minute); !errors.Is(err, ErrTooMany) {
		t.Fatalf("err = %v, want ErrTooMany", err)
	}
	if err := s.Put("c0", PlatformMac, time.Minute); err != nil {
		t.Fatalf("refresh at the cap: %v", err)
	}
	// Expired entries free their slot.
	c.advance(2 * time.Minute)
	if err := s.Put("overflow", PlatformMac, time.Minute); err != nil {
		t.Fatalf("after expiry: %v", err)
	}
}

func TestListIsSortedByClientID(t *testing.T) {
	s, _ := newTestStore()
	_ = s.Put("b", PlatformMac, time.Minute)
	_ = s.Put("a", PlatformMac, time.Minute)
	got := s.List()
	if len(got) != 2 || got[0].ClientID != "a" || got[1].ClientID != "b" {
		t.Fatalf("List = %+v", got)
	}
}
