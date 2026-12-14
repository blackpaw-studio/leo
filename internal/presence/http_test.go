package presence

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func serve(h http.HandlerFunc, method, path, body string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /api/v1/presence", h)
	mux.HandleFunc("DELETE /api/v1/presence/{client_id}", h)
	mux.HandleFunc("GET /api/v1/presence", h)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

func errCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var env struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("body %q: %v", rec.Body.String(), err)
	}
	if env.OK || env.Error == "" {
		t.Fatalf("want an error envelope, got %q", rec.Body.String())
	}
	return env.Code
}

func TestPutHandler(t *testing.T) {
	s, _ := newTestStore()
	h := PutHandler(s)

	rec := serve(h, "PUT", "/api/v1/presence", `{"client_id":"mac-1","platform":"mac","ttl_s":150}`)
	if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Fatalf("status %d body %q, want empty 204", rec.Code, rec.Body.String())
	}
	if !s.Active() {
		t.Fatal("PUT must create the claim")
	}
	if got := s.List(); got[0].ExpiresAt.Sub(newTestClockStart()) != 150*time.Second {
		t.Errorf("ttl not applied: %+v", got)
	}
}

func newTestClockStart() time.Time { return time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC) }

func TestPutHandlerRejectsBadRequests(t *testing.T) {
	for name, body := range map[string]string{
		"missing ttl":      `{"client_id":"mac-1","platform":"mac"}`,
		"zero ttl":         `{"client_id":"mac-1","platform":"mac","ttl_s":0}`,
		"bad platform":     `{"client_id":"mac-1","platform":"ios","ttl_s":60}`,
		"bad id":           `{"client_id":"a/b","platform":"mac","ttl_s":60}`,
		"unknown field":    `{"client_id":"mac-1","platform":"mac","ttl_s":60,"x":1}`,
		"not json":         `nope`,
		"oversized body":   `{"client_id":"` + strings.Repeat("a", 5000) + `","platform":"mac","ttl_s":60}`,
		"trailing garbage": `{"client_id":"mac-1","platform":"mac","ttl_s":60} {}`,
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := newTestStore()
			rec := serve(PutHandler(s), "PUT", "/api/v1/presence", body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400", rec.Code)
			}
			if code := errCode(t, rec); code != CodeInvalidRequest {
				t.Errorf("code %q, want %q", code, CodeInvalidRequest)
			}
			if s.Active() {
				t.Error("rejected request created a claim")
			}
		})
	}
}

func TestPutHandlerTooMany(t *testing.T) {
	s, _ := newTestStore()
	for i := 0; i < MaxEntries; i++ {
		_ = s.Put("c"+strings.Repeat("x", i), PlatformMac, time.Minute)
	}
	rec := serve(PutHandler(s), "PUT", "/api/v1/presence", `{"client_id":"extra","platform":"mac","ttl_s":60}`)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status %d, want 429", rec.Code)
	}
	if code := errCode(t, rec); code != CodeTooManyClients {
		t.Errorf("code %q, want %q", code, CodeTooManyClients)
	}
}

func TestDeleteHandlerIsIdempotent(t *testing.T) {
	s, _ := newTestStore()
	_ = s.Put("mac-1", PlatformMac, time.Minute)
	for i := 0; i < 2; i++ {
		rec := serve(DeleteHandler(s), "DELETE", "/api/v1/presence/mac-1", "")
		if rec.Code != http.StatusNoContent {
			t.Fatalf("call %d: status %d, want 204", i, rec.Code)
		}
	}
	if s.Active() {
		t.Fatal("DELETE must drop the claim")
	}
}

func TestListHandler(t *testing.T) {
	s, _ := newTestStore()
	_ = s.Put("mac-1", PlatformMac, 150*time.Second)
	rec := serve(ListHandler(s), "GET", "/api/v1/presence", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	var env struct {
		OK   bool    `json:"ok"`
		Data []Entry `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if !env.OK || len(env.Data) != 1 || env.Data[0].ClientID != "mac-1" || env.Data[0].Platform != "mac" {
		t.Fatalf("body %q", rec.Body.String())
	}
}

func TestListHandlerEmptyIsArray(t *testing.T) {
	s, _ := newTestStore()
	rec := serve(ListHandler(s), "GET", "/api/v1/presence", "")
	if !strings.Contains(rec.Body.String(), `"data":[]`) {
		t.Fatalf("want an empty array, got %q", rec.Body.String())
	}
}
