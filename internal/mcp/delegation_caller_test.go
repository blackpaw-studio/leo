package mcp

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/leotools"
)

// queryCapture serves the delegation endpoints and records each GET's real
// query string, which the shared fake daemon drops.
func queryCapture(t *testing.T) (*daemonClient, func() []url.Values) {
	t.Helper()
	var queries []url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/delegation/resolve":
			queries = append(queries, r.URL.Query())
			_, _ = w.Write([]byte(`{"ok":true,"data":{"role":"implement","profile":"b","template":"two"}}`))
		case r.URL.Path == "/api/delegation":
			queries = append(queries, r.URL.Query())
			_, _ = w.Write([]byte(`{"ok":true,"data":"profile\trole\n"}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true,"data":{"id":"d-1","harness":"claude","model":"sonnet","cwd":"/tmp"}}`))
		}
	}))
	t.Cleanup(srv.Close)
	return newDaemonClient(strings.TrimPrefix(srv.URL, "http://127.0.0.1:"), ""), func() []url.Values { return queries }
}

func TestRoleDispatchResolvesAsTheCallingAgent(t *testing.T) {
	client, queries := queryCapture(t)
	reg := newRegistry(client, "rocket-1", leotools.Permissions{})
	if _, err := callTool(reg, "leo_dispatch", map[string]any{"role": "implement", "prompt": "go", "cwd": "/tmp"}); err != nil {
		t.Fatal(err)
	}
	got := queries()
	if len(got) != 1 || got[0].Get("role") != "implement" || got[0].Get("from") != "rocket-1" || got[0].Has("parent_dispatch_id") {
		t.Fatalf("resolve queries = %v", got)
	}
}

func TestRoleDispatchInsideADispatchResolvesUnderItsParent(t *testing.T) {
	client, queries := queryCapture(t)
	reg := newRegistry(client, "inherited-name", leotools.Permissions{}, withDispatchID("d-self"))
	if _, err := callTool(reg, "leo_dispatch", map[string]any{"role": "implement", "prompt": "go", "cwd": "/tmp"}); err != nil {
		t.Fatal(err)
	}
	got := queries()
	if len(got) != 1 || got[0].Get("parent_dispatch_id") != "d-self" || got[0].Has("from") {
		t.Fatalf("resolve queries = %v", got)
	}
}

func TestLeoDelegationReportsForTheCaller(t *testing.T) {
	for _, tc := range []struct {
		dispatchID, wantFrom, wantParent string
	}{{"", "rocket-1", ""}, {"d-self", "", "d-self"}} {
		client, queries := queryCapture(t)
		reg := newRegistry(client, "rocket-1", leotools.Permissions{}, withDispatchID(tc.dispatchID))
		if _, err := callTool(reg, "leo_delegation", map[string]any{}); err != nil {
			t.Fatal(err)
		}
		got := queries()
		if len(got) != 1 || got[0].Get("from") != tc.wantFrom || got[0].Get("parent_dispatch_id") != tc.wantParent {
			t.Fatalf("dispatchID %q: status queries = %v", tc.dispatchID, got)
		}
	}
}
