package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/agent"
	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/sidebarlayout"
)

type fakeSectionRules struct {
	res sidebarlayout.PlaceResult
	err error
}

func (f fakeSectionRules) ApplySectionRules() (sidebarlayout.PlaceResult, error) { return f.res, f.err }

func applyRules(t *testing.T, s *Server, token string) (int, string) {
	t.Helper()
	w := chatRequest(t, s, http.MethodPost, "/api/v1/sidebar/layout/apply-rules", token, "")
	return w.Code, w.Body.String()
}

func TestApplySectionRules_PlacesOnlyUngroupedMatchingAgents(t *testing.T) {
	s, store := newSidebarServer(t)
	if _, err := store.Put(0, []sidebarlayout.Section{{ID: layoutIDA, Name: "Mine", Density: "rows", Agents: []string{"incident-grouped"}}}, nil); err != nil {
		t.Fatal(err)
	}
	rules := config.AppearanceRuleList{{When: config.AppearanceCondition{Field: "name", Op: "contains", Value: "incident"}, Section: "Incident"}}
	s.sectionRules = agent.SectionRules{
		Placer: agent.SectionPlacer{Store: store, Config: func() (*config.Config, error) { return &config.Config{AppearanceRules: &rules}, nil }},
		Agents: func() []agent.Record {
			return []agent.Record{{Name: "incident-grouped"}, {Name: "incident-new"}, {Name: "olympus"}}
		},
	}

	code, body := applyRules(t, s, testAPIToken)

	if code != http.StatusOK {
		t.Fatalf("status = %d, body %s", code, body)
	}
	var env struct {
		OK   bool                      `json:"ok"`
		Data sidebarlayout.PlaceResult `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatal(err)
	}
	if !env.OK || len(env.Data.Placed) != 1 || env.Data.Placed[0] != (sidebarlayout.PlacedAgent{Agent: "incident-new", Section: "Incident"}) ||
		len(env.Data.CreatedSections) != 1 || env.Data.CreatedSections[0] != "Incident" {
		t.Fatalf("response = %s", body)
	}
	got := store.Get()
	if len(got.Sections) != 2 || len(got.Sections[0].Agents) != 1 || got.Sections[0].Agents[0] != "incident-grouped" {
		t.Fatalf("layout = %+v, want the grouped agent left in Mine", got)
	}
}

func TestApplySectionRules_ArraysAreEmptyNotNull(t *testing.T) {
	s, _ := newSidebarServer(t)
	s.sectionRules = fakeSectionRules{res: sidebarlayout.PlaceResult{}}

	code, body := applyRules(t, s, testAPIToken)

	if code != http.StatusOK || !strings.Contains(body, `"placed":[]`) || !strings.Contains(body, `"created_sections":[]`) {
		t.Fatalf("status %d body %s, want empty arrays", code, body)
	}
}

func TestApplySectionRules_503WithoutAService(t *testing.T) {
	s := newTokenSplitServer(t)
	if code, _ := applyRules(t, s, testAPIToken); code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", code)
	}
}

func TestApplySectionRules_FullLayoutIs422(t *testing.T) {
	s, _ := newSidebarServer(t)
	s.sectionRules = fakeSectionRules{err: &sidebarlayout.ValidationError{Reason: "at most 20 sections are allowed"}}

	code, body := applyRules(t, s, testAPIToken)

	if code != http.StatusUnprocessableEntity || !strings.Contains(body, CodeInvalidLayout) {
		t.Fatalf("status %d body %s, want 422 invalid_layout", code, body)
	}
}

func TestApplySectionRules_OtherErrorsAre500(t *testing.T) {
	s, _ := newSidebarServer(t)
	s.sectionRules = fakeSectionRules{err: errors.New("disk full")}
	if code, _ := applyRules(t, s, testAPIToken); code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", code)
	}
}

func TestApplySectionRules_RefusesTheAgentToken(t *testing.T) {
	s, _ := newSidebarServer(t)
	s.sectionRules = fakeSectionRules{}
	if code, _ := applyRules(t, s, testAgentToken); code != http.StatusForbidden {
		t.Fatalf("agent token: status = %d, want 403", code)
	}
	if code, _ := applyRules(t, s, ""); code != http.StatusUnauthorized {
		t.Fatalf("no token: status = %d, want 401", code)
	}
}
