package web

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/devices"
	"github.com/blackpaw-studio/leo/internal/presence"
)

func presenceServer(t *testing.T) (s *Server, store *presence.Store, deviceToken string) {
	t.Helper()
	store = presence.New()
	s = newTokenSplitServer(t)
	s.presence = store
	ds := devices.NewStore(filepath.Join(t.TempDir(), "state"), nil)
	s.devices = ds
	code, _, err := ds.NewPairingCode()
	if err != nil {
		t.Fatal(err)
	}
	_, deviceToken, err = ds.Pair(code, "phone")
	if err != nil {
		t.Fatal(err)
	}
	return s, store, deviceToken
}

const presenceBody = `{"client_id":"mac-1","platform":"mac","ttl_s":150}`

func TestAPIPresenceRoutesAcceptOperatorAndDeviceTokens(t *testing.T) {
	s, store, deviceToken := presenceServer(t)
	for name, tok := range map[string]string{"operator": testAPIToken, "device": deviceToken} {
		t.Run(name, func(t *testing.T) {
			if w := requestAs(t, s, "PUT", "/api/v1/presence", tok, presenceBody); w.Code != http.StatusNoContent {
				t.Fatalf("PUT = %d %s, want 204", w.Code, w.Body)
			}
			w := requestAs(t, s, "GET", "/api/v1/presence", tok, "")
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"client_id":"mac-1"`) {
				t.Fatalf("GET = %d %s, want the live entry", w.Code, w.Body)
			}
			if !store.Active() {
				t.Fatal("PUT must reach the shared store")
			}
			if w := requestAs(t, s, "DELETE", "/api/v1/presence/mac-1", tok, ""); w.Code != http.StatusNoContent {
				t.Fatalf("DELETE = %d, want 204", w.Code)
			}
			if store.Active() {
				t.Fatal("DELETE must drop the claim")
			}
		})
	}
}

func TestAPIPresenceRoutesRefuseTheAgentTokenAndAnonymous(t *testing.T) {
	s, store, _ := presenceServer(t)
	routes := []struct{ method, path, body string }{
		{"PUT", "/api/v1/presence", presenceBody},
		{"GET", "/api/v1/presence", ""},
		{"DELETE", "/api/v1/presence/mac-1", ""},
	}
	for _, tc := range []struct {
		name, token string
		want        int
	}{
		{"agent token", testAgentToken, http.StatusForbidden},
		{"no token", "", http.StatusUnauthorized},
	} {
		for _, r := range routes {
			if w := requestAs(t, s, r.method, r.path, tc.token, r.body); w.Code != tc.want {
				t.Errorf("%s: %s %s = %d, want %d", tc.name, r.method, r.path, w.Code, tc.want)
			}
		}
	}
	if store.Active() {
		t.Fatal("a refused caller must not create presence")
	}
}

func TestAPIPresenceWithoutAStoreIs503(t *testing.T) {
	s := newTokenSplitServer(t)
	if w := requestAs(t, s, "GET", "/api/v1/presence", testAPIToken, ""); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET = %d, want 503", w.Code)
	}
}
