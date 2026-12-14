package cli

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/presence"
)

var presenceNow = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

func TestPresenceLine(t *testing.T) {
	tests := []struct {
		name    string
		entries []presence.Entry
		want    string
	}{
		{"none", nil, "none"},
		{"one", []presence.Entry{{ClientID: "a", Platform: "mac", ExpiresAt: presenceNow.Add(2*time.Minute + 10*time.Second)}}, "1 client (mac, expires in 2m10s) — iOS push held"},
		{"two", []presence.Entry{
			{ClientID: "a", Platform: "mac", ExpiresAt: presenceNow.Add(2*time.Minute + 10*time.Second)},
			{ClientID: "b", Platform: "mac", ExpiresAt: presenceNow.Add(45 * time.Second)},
		}, "2 clients (mac, expires in 2m10s; mac, expires in 45s) — iOS push held"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := presenceLine(newStatusPresence(tc.entries, presenceNow)); got != tc.want {
				t.Fatalf("line = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNewStatusPresenceReportsHeldState(t *testing.T) {
	if p := newStatusPresence(nil, presenceNow); p.Held || len(p.Clients) != 0 {
		t.Fatalf("empty = %+v", p)
	}
	p := newStatusPresence([]presence.Entry{{ClientID: "a", Platform: "mac", ExpiresAt: presenceNow.Add(time.Minute)}}, presenceNow)
	if !p.Held || len(p.Clients) != 1 || p.Clients[0].ExpiresInSeconds != 60 {
		t.Fatalf("one = %+v", p)
	}
}

func TestParsePresenceDecodesTheDaemonEnvelopeData(t *testing.T) {
	entries, err := parsePresence(json.RawMessage(`[{"client_id":"mac-1","platform":"mac","expires_at":"2026-12-13T12:02:10Z"}]`))
	if err != nil || len(entries) != 1 || entries[0].ClientID != "mac-1" || !entries[0].ExpiresAt.Equal(presenceNow.Add(130*time.Second)) {
		t.Fatalf("entries = %+v, err = %v", entries, err)
	}
	if _, err := parsePresence(json.RawMessage(`{"nope":1}`)); err == nil {
		t.Fatal("want an error for a non-list body")
	}
}

// A failed presence fetch drops the field; the report still builds.
func TestStatusPresenceFetchFailureOmitsTheField(t *testing.T) {
	got := statusPresenceFrom(func() ([]presence.Entry, error) { return nil, errTestFetch }, presenceNow)
	if got != nil {
		t.Fatalf("presence = %+v, want nil", got)
	}
	b, _ := json.Marshal(StatusReport{})
	if string(b) == "" || json.Valid(b) == false {
		t.Fatal("report must still marshal")
	}
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if _, ok := m["presence"]; ok {
		t.Fatalf("presence key present with a nil field: %s", b)
	}
}

var errTestFetch = errors.New("daemon unreachable")
