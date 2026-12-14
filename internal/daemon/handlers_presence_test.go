package daemon

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/presence"
)

func startPresenceTestServer(t *testing.T, opts ...Option) *http.Client {
	t.Helper()
	sockPath := tmpSockPath(t, "p.sock")
	s := New(sockPath, writeTestConfig(t, t.TempDir()), nil, opts...)
	if err := s.Start(); err != nil {
		t.Fatalf("Start() error: %v", err)
	}
	t.Cleanup(func() { s.Shutdown() }) //nolint:errcheck
	return socketHTTPClient(sockPath)
}

func presenceDo(t *testing.T, c *http.Client, method, path, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, "http://localhost"+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestPresenceSocketRoutesPutListDelete(t *testing.T) {
	store := presence.New()
	c := startPresenceTestServer(t, WithPresence(store))

	if code, _ := presenceDo(t, c, "PUT", "/api/v1/presence", `{"client_id":"mac-1","platform":"mac","ttl_s":150}`); code != http.StatusNoContent {
		t.Fatalf("PUT = %d, want 204", code)
	}
	code, body := presenceDo(t, c, "GET", "/api/v1/presence", "")
	if code != http.StatusOK || !strings.Contains(body, `"client_id":"mac-1"`) {
		t.Fatalf("GET = %d %q, want the entry listed", code, body)
	}
	if !store.Active() {
		t.Fatal("the socket PUT must reach the shared store")
	}
	for i := 0; i < 2; i++ {
		if code, _ := presenceDo(t, c, "DELETE", "/api/v1/presence/mac-1", ""); code != http.StatusNoContent {
			t.Fatalf("DELETE #%d = %d, want 204", i, code)
		}
	}
	if store.Active() {
		t.Fatal("DELETE must drop the claim")
	}
}

func TestPresenceSocketRoutesWithoutAStoreAnswer503(t *testing.T) {
	c := startPresenceTestServer(t)
	for _, tc := range [][2]string{{"GET", "/api/v1/presence"}, {"PUT", "/api/v1/presence"}, {"DELETE", "/api/v1/presence/x"}} {
		code, body := presenceDo(t, c, tc[0], tc[1], `{}`)
		if code != http.StatusServiceUnavailable || !strings.Contains(body, presence.CodeUnavailable) {
			t.Errorf("%s %s = %d %q, want 503 %s", tc[0], tc[1], code, body, presence.CodeUnavailable)
		}
	}
}
