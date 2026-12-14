package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/blackpaw-studio/leo/internal/daemon"
	"github.com/blackpaw-studio/leo/internal/presence"
)

// StatusPresence reports which clients hold presence, so "why didn't my
// phone buzz" has an answer: while Held, the daemon drops iOS pushes.
type StatusPresence struct {
	Held    bool                   `json:"held"`
	Clients []StatusPresenceClient `json:"clients"`
}

// StatusPresenceClient is one live presence claim.
type StatusPresenceClient struct {
	ClientID         string `json:"client_id"`
	Platform         string `json:"platform"`
	ExpiresInSeconds int    `json:"expires_in_s"`
}

// newStatusPresence summarizes entries as of now.
func newStatusPresence(entries []presence.Entry, now time.Time) *StatusPresence {
	out := &StatusPresence{Held: len(entries) > 0, Clients: []StatusPresenceClient{}}
	for _, e := range entries {
		out.Clients = append(out.Clients, StatusPresenceClient{
			ClientID:         e.ClientID,
			Platform:         e.Platform,
			ExpiresInSeconds: int(e.ExpiresAt.Sub(now).Round(time.Second) / time.Second),
		})
	}
	return out
}

// presenceLine renders p for `leo status`: "none", or each claim with its
// time to expiry.
func presenceLine(p *StatusPresence) string {
	if !p.Held {
		return "none"
	}
	parts := make([]string, 0, len(p.Clients))
	for _, c := range p.Clients {
		parts = append(parts, fmt.Sprintf("%s, expires in %s", c.Platform, time.Duration(c.ExpiresInSeconds)*time.Second))
	}
	noun := "clients"
	if len(p.Clients) == 1 {
		noun = "client"
	}
	return fmt.Sprintf("%d %s (%s) — iOS push held", len(p.Clients), noun, strings.Join(parts, "; "))
}

// statusPresenceFrom builds the report field from fetch. A failed fetch
// yields nil, which omits the field: status must not fail over presence.
func statusPresenceFrom(fetch func() ([]presence.Entry, error), now time.Time) *StatusPresence {
	entries, err := fetch()
	if err != nil {
		return nil
	}
	return newStatusPresence(entries, now)
}

// parsePresence decodes the data of the daemon's GET /api/v1/presence.
func parsePresence(data json.RawMessage) ([]presence.Entry, error) {
	var entries []presence.Entry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("decoding presence: %w", err)
	}
	return entries, nil
}

// fetchPresence reads the live claims over the daemon socket.
func fetchPresence(ctx context.Context, homePath string) ([]presence.Entry, error) {
	resp, err := daemon.Send(ctx, homePath, "GET", "/api/v1/presence", nil)
	if err != nil {
		return nil, err
	}
	if !resp.OK {
		return nil, fmt.Errorf("presence: %s", resp.Error)
	}
	return parsePresence(resp.Data)
}
