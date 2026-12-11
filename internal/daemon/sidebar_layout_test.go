package daemon

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/agent"
	"github.com/blackpaw-studio/leo/internal/agentstore"
	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/sidebarlayout"
)

const (
	layoutIDA = "5C1E0000-0000-4000-8000-00000000000A"
	layoutIDB = "9A0B0000-0000-4000-8000-00000000000B"
)

// newSidebarParityServer is a parity server with a sidebar store attached to
// the socket and web server alike, and wired into a real agent.Manager that
// holds stopped records for names.
func newSidebarParityServer(t *testing.T, names ...string) *parityServer {
	t.Helper()
	var store *sidebarlayout.Store
	return newParityServerWithAgents(t, func(cfgPath string) *agent.Manager {
		home := filepath.Dir(cfgPath)
		for _, n := range names {
			if err := agentstore.Save(home, agentstore.Record{Name: n, Template: "coder", Stopped: true, Workspace: "/w", SessionID: n}); err != nil {
				t.Fatal(err)
			}
		}
		m := agent.New(func() (*config.Config, error) { return config.Load(cfgPath) }, nopSupervisor{}, "", "")
		m.SetNameObserver(sidebarlayout.Observer{Store: store})
		return m
	}, func(s *Server, cfgPath string) {
		var err error
		if store, err = sidebarlayout.Open(filepath.Dir(cfgPath), nil); err != nil {
			t.Fatal(err)
		}
		s.SetSidebarLayout(store)
	})
}

func TestSidebarLayoutRoutesSocketWebParity(t *testing.T) {
	p := newSidebarParityServer(t)
	same := func(label string, a, b *httptest.ResponseRecorder) {
		t.Helper()
		if a.Code != b.Code || a.Body.String() != b.Body.String() {
			t.Errorf("%s differs:\n socket %d %s\n web    %d %s", label, a.Code, a.Body, b.Code, b.Body)
		}
	}

	a, b := p.do(http.MethodGet, "/sidebar/layout", "", nil)
	same("GET empty", a, b)
	if a.Code != http.StatusOK || strings.TrimSpace(a.Body.String()) != `{"ok":true,"data":{"rev":0,"sections":[]}}` {
		t.Fatalf("GET empty = %d %s", a.Code, a.Body)
	}

	body := map[string]any{"base_rev": 0, "sections": []any{
		map[string]any{"id": layoutIDA, "name": "Assistants", "density": "tiles", "agents": []string{"home"}},
	}}
	a, _ = p.do(http.MethodPut, "/sidebar/layout", "", body)
	if a.Code != http.StatusOK || !strings.Contains(a.Body.String(), `"rev":1`) {
		t.Fatalf("socket PUT = %d %s", a.Code, a.Body)
	}
	a, b = p.do(http.MethodGet, "/sidebar/layout", "", nil)
	same("GET after a socket write", a, b)
	if !strings.Contains(b.Body.String(), `"name":"Assistants"`) {
		t.Fatalf("web does not see the socket's write: %s", b.Body)
	}

	a, b = p.do(http.MethodPut, "/sidebar/layout", "", body)
	same("409", a, b)
	if a.Code != http.StatusConflict || !strings.Contains(a.Body.String(), `"code":"conflict"`) || !strings.Contains(a.Body.String(), `"rev":1`) {
		t.Fatalf("stale PUT = %d %s", a.Code, a.Body)
	}

	bad := map[string]any{"base_rev": 1, "sections": []any{map[string]any{"id": "nope", "name": "x", "density": "rows", "agents": []string{}}}}
	a, b = p.do(http.MethodPut, "/sidebar/layout", "", bad)
	same("400", a, b)
	if a.Code != http.StatusBadRequest || !strings.Contains(a.Body.String(), `"code":"invalid_layout"`) {
		t.Fatalf("invalid PUT = %d %s", a.Code, a.Body)
	}
}

// Deleting an agent through the socket drops it from the layout, and
// renaming one keeps it in its section.
func TestAgentDeleteAndRenameKeepTheSidebarLayoutInStep(t *testing.T) {
	p := newSidebarParityServer(t, "leo-x", "leo-y")
	body := map[string]any{"base_rev": 0, "sections": []any{
		map[string]any{"id": layoutIDB, "name": "Pinned", "density": "rows", "agents": []string{"leo-x", "leo-y"}},
	}}
	if a, _ := p.do(http.MethodPut, "/sidebar/layout", "", body); a.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", a.Code, a.Body)
	}

	if a, _ := p.do(http.MethodDelete, "/agents/leo-x", "", nil); a.Code != http.StatusOK {
		t.Fatalf("DELETE = %d %s", a.Code, a.Body)
	}
	a, _ := p.do(http.MethodGet, "/sidebar/layout", "", nil)
	if strings.Contains(a.Body.String(), "leo-x") || !strings.Contains(a.Body.String(), `"rev":2`) {
		t.Fatalf("layout after delete = %s, want leo-x gone at rev 2", a.Body)
	}

	if a, _ := p.do(http.MethodPost, "/agents/leo-y/rename", "", map[string]any{"new_name": "leo-z"}); a.Code != http.StatusOK {
		t.Fatalf("rename = %d %s", a.Code, a.Body)
	}
	a, _ = p.do(http.MethodGet, "/sidebar/layout", "", nil)
	if !strings.Contains(a.Body.String(), `"agents":["leo-z"]`) || !strings.Contains(a.Body.String(), `"rev":3`) {
		t.Fatalf("layout after rename = %s, want leo-z in Pinned at rev 3", a.Body)
	}
}

type fakeSectionRules struct{ res sidebarlayout.PlaceResult }

func (f fakeSectionRules) ApplySectionRules() (sidebarlayout.PlaceResult, error) { return f.res, nil }

// POST /sidebar/layout/apply-rules answers the same bytes on the socket and
// on /api/v1, and 503 on both when no service is attached.
func TestApplySectionRulesRouteSocketWebParity(t *testing.T) {
	p := newSidebarParityServer(t)
	a, b := p.do(http.MethodPost, "/sidebar/layout/apply-rules", "", nil)
	if a.Code != http.StatusServiceUnavailable || a.Code != b.Code || a.Body.String() != b.Body.String() {
		t.Fatalf("unattached: socket %d %s, web %d %s; want matching 503s", a.Code, a.Body, b.Code, b.Body)
	}

	p = newParityServerWithAgents(t, nil, func(s *Server, _ string) {
		s.SetSectionRules(fakeSectionRules{res: sidebarlayout.PlaceResult{
			Placed:          []sidebarlayout.PlacedAgent{{Agent: "incident-a", Section: "Incident"}},
			CreatedSections: []string{"Incident"},
		}})
	})
	a, b = p.do(http.MethodPost, "/sidebar/layout/apply-rules", "", nil)
	const want = `{"ok":true,"data":{"placed":[{"agent":"incident-a","section":"Incident"}],"created_sections":["Incident"]}}`
	if a.Code != http.StatusOK || strings.TrimSpace(a.Body.String()) != want || a.Code != b.Code || a.Body.String() != b.Body.String() {
		t.Fatalf("attached: socket %d %s, web %d %s; want matching %s", a.Code, a.Body, b.Code, b.Body, want)
	}
}
