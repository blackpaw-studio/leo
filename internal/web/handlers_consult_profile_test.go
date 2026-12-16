package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/agent"
	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/consult"
)

// profileServer has templates one/two, a default profile "a" routing implement
// to one, and a profile "b" routing it to two. Agent "rk" runs template rocket
// (delegation_profile: b); agent "plain" runs template one (no profile).
func profileServer(t *testing.T) *Server {
	t.Helper()
	cfg := &config.Config{
		Templates: map[string]config.TemplateConfig{
			"one": {}, "two": {}, "rocket": {DelegationProfile: "b"},
		},
		Delegation: &config.DelegationConfig{
			ActiveProfile: "a",
			Profiles: map[string]config.Profile{
				"a": {Roles: map[string]config.RoleTarget{"implement": {Template: "one"}, "review": {Template: "one"}}},
				"b": {Roles: map[string]config.RoleTarget{"implement": {Template: "two"}}},
			},
		},
	}
	s, _ := newTestServerWithConfigFile(t, cfg)
	s.agentSvc = &mockAgentService{records: []agent.Record{
		{Name: "rk", Template: "rocket"},
		{Name: "plain", Template: "one"},
	}}
	s.consults.ExecCommandContext = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "echo", `{"type":"result","result":"ok"}`)
	}
	return s
}

func lastRecord(t *testing.T, s *Server, id string) consult.Record {
	t.Helper()
	rec, err := s.consults.Get(id)
	if err != nil {
		t.Fatalf("Get(%s): %v", id, err)
	}
	return rec
}

func startViaAPI(t *testing.T, s *Server, body string) consult.Record {
	t.Helper()
	code, got := dispatchRole(t, s, body)
	if code != http.StatusOK {
		t.Fatalf("dispatch %s: %d %s", body, code, got)
	}
	var out struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(got), &out); err != nil {
		t.Fatal(err)
	}
	return lastRecord(t, s, out.Data.ID)
}

func TestDispatchFromTemplateProfileAgentRoutesUnderThatProfile(t *testing.T) {
	s := profileServer(t)
	rec := startViaAPI(t, s, `{"from":"rk","role":"implement","prompt":"x","cwd":"/tmp","mode":"headless"}`)
	if rec.Template != "two" || rec.Profile != "b" {
		t.Fatalf("template=%q profile=%q, want two/b", rec.Template, rec.Profile)
	}
}

func TestDispatchFromTemplateProfileAgentFallsBackForUnmappedRole(t *testing.T) {
	s := profileServer(t)
	rec := startViaAPI(t, s, `{"from":"rk","role":"review","prompt":"x","cwd":"/tmp","mode":"headless"}`)
	if rec.Template != "one" || rec.Profile != "b" {
		t.Fatalf("template=%q profile=%q, want one (fallback) under b", rec.Template, rec.Profile)
	}
}

func TestDispatchFromAgentWithoutTemplateProfileUsesActive(t *testing.T) {
	s := profileServer(t)
	for _, from := range []string{"plain", "task:nightly", "ghost", ""} {
		rec := startViaAPI(t, s, `{"from":"`+from+`","role":"implement","prompt":"x","cwd":"/tmp","mode":"headless"}`)
		if rec.Template != "one" || rec.Profile != "a" {
			t.Fatalf("from %q: template=%q profile=%q, want one/a", from, rec.Template, rec.Profile)
		}
	}
}

func TestExpectTemplateIsCheckedAgainstTheEffectiveProfile(t *testing.T) {
	s := profileServer(t)
	code, got := dispatchRole(t, s, `{"from":"rk","role":"implement","expect_template":"one","prompt":"x","cwd":"/tmp"}`)
	if code != http.StatusConflict {
		t.Fatalf("stale expectation under the template profile: %d %s", code, got)
	}
	startViaAPI(t, s, `{"from":"rk","role":"implement","expect_template":"two","prompt":"x","cwd":"/tmp","mode":"headless"}`)
}

// An agent launched before per-template profiles resolves roles client-side
// under the active profile, so its expect_template never matches. Retrying
// cannot clear that; the answer must say to relaunch.
func TestStaleExpectTemplateFromAnOldMCPTellsTheAgentToRelaunch(t *testing.T) {
	s := profileServer(t)
	// "one" is what the active profile resolves implement to; rk's template profile says "two".
	code, got := dispatchRole(t, s, `{"from":"rk","role":"implement","expect_template":"one","prompt":"x","cwd":"/tmp"}`)
	if code != http.StatusConflict || !strings.Contains(got, "relaunch") || strings.Contains(got, "retry") {
		t.Fatalf("%d %s", code, got)
	}
	// A caller on the active profile keeps the ordinary retry hint.
	code, got = dispatchRole(t, s, `{"from":"plain","role":"implement","expect_template":"two","prompt":"x","cwd":"/tmp"}`)
	if code != http.StatusConflict || !strings.Contains(got, "retry") || strings.Contains(got, "relaunch") {
		t.Fatalf("%d %s", code, got)
	}
}

func TestExplicitTemplateDispatchRecordsTheEffectiveProfile(t *testing.T) {
	s := profileServer(t)
	rec := startViaAPI(t, s, `{"from":"rk","template":"one","prompt":"x","cwd":"/tmp","mode":"headless"}`)
	if rec.Profile != "b" {
		t.Fatalf("profile = %q, want b so its children keep it", rec.Profile)
	}
}

func TestNestedDispatchInheritsParentProfileNotCallerTemplate(t *testing.T) {
	s := profileServer(t)
	parent := startViaAPI(t, s, `{"from":"rk","role":"implement","prompt":"x","cwd":"/tmp","mode":"headless"}`)
	// A subagent reports whatever process name it inherited; "plain" has no
	// profile of its own, but the tree is on b.
	child := startViaAPI(t, s, `{"from":"plain","role":"implement","parent_dispatch_id":"`+parent.ID+`","prompt":"x","cwd":"/tmp","mode":"headless"}`)
	if child.Template != "two" || child.Profile != "b" {
		t.Fatalf("child template=%q profile=%q, want two/b", child.Template, child.Profile)
	}
}

func TestNestedDispatchUnderUnknownParentIsRefused(t *testing.T) {
	s := profileServer(t)
	code, got := dispatchRole(t, s, `{"from":"rk","role":"implement","parent_dispatch_id":"d-nonexistent","prompt":"x","cwd":"/tmp"}`)
	if code != http.StatusBadRequest || !strings.Contains(got, consult.PolicyRefusedCode) {
		t.Fatalf("%d %s", code, got)
	}
}

func getDelegation(t *testing.T, s *Server, handler func(http.ResponseWriter, *http.Request), target string) (int, string) {
	t.Helper()
	w := httptest.NewRecorder()
	handler(w, httptest.NewRequest(http.MethodGet, target, nil))
	return w.Code, w.Body.String()
}

func TestDelegationResolveReportsCallerProfileAndFallback(t *testing.T) {
	s := profileServer(t)
	code, got := getDelegation(t, s, s.handleAPIDelegationResolve, "/api/delegation/resolve?role=implement&from=rk")
	if code != http.StatusOK || !strings.Contains(got, `"profile":"b"`) || !strings.Contains(got, `"template":"two"`) || strings.Contains(got, `"fallback"`) {
		t.Fatalf("%d %s", code, got)
	}
	code, got = getDelegation(t, s, s.handleAPIDelegationResolve, "/api/delegation/resolve?role=review&from=rk")
	if code != http.StatusOK || !strings.Contains(got, `"profile":"b"`) || !strings.Contains(got, `"template":"one"`) || !strings.Contains(got, `"fallback":true`) {
		t.Fatalf("%d %s", code, got)
	}
}

func TestDelegationResolveWithoutCallerIsUnchanged(t *testing.T) {
	s := profileServer(t)
	code, got := getDelegation(t, s, s.handleAPIDelegationResolve, "/api/delegation/resolve?role=implement")
	if code != http.StatusOK || !strings.Contains(got, `"profile":"a"`) || !strings.Contains(got, `"template":"one"`) || strings.Contains(got, `"fallback"`) {
		t.Fatalf("%d %s", code, got)
	}
}

func TestDelegationStatusUnderCallerProfileMarksFallbacks(t *testing.T) {
	s := profileServer(t)
	_, got := getDelegation(t, s, s.handleAPIDelegation, "/api/delegation?from=rk")
	for _, want := range []string{`\tfallback\n`, `b\timplement\ttwo`, `b\treview\tone`} {
		if !strings.Contains(got, want) {
			t.Fatalf("status missing %q: %s", want, got)
		}
	}
	_, plain := getDelegation(t, s, s.handleAPIDelegation, "/api/delegation")
	if strings.Contains(plain, "fallback") || !strings.Contains(plain, `a\timplement\tone`) {
		t.Fatalf("status without a caller changed: %s", plain)
	}
}

func TestDelegationEndpointsFollowTheParentDispatchProfile(t *testing.T) {
	s := profileServer(t)
	parent := startViaAPI(t, s, `{"from":"rk","role":"implement","prompt":"x","cwd":"/tmp","mode":"headless"}`)
	code, got := getDelegation(t, s, s.handleAPIDelegationResolve, "/api/delegation/resolve?role=implement&from=plain&parent_dispatch_id="+parent.ID)
	if code != http.StatusOK || !strings.Contains(got, `"profile":"b"`) {
		t.Fatalf("%d %s", code, got)
	}
}

func TestDelegationEndpointsRejectBadParents(t *testing.T) {
	s := profileServer(t)
	for _, target := range []string{"/api/delegation/resolve?role=implement&parent_dispatch_id=", "/api/delegation?parent_dispatch_id=bad%20id", "/api/delegation/resolve?role=implement&parent_dispatch_id=d-nonexistent"} {
		handler := s.handleAPIDelegationResolve
		if strings.HasPrefix(target, "/api/delegation?") {
			handler = s.handleAPIDelegation
		}
		code, got := getDelegation(t, s, handler, target)
		wantBad := !strings.HasSuffix(target, "parent_dispatch_id=")
		if wantBad && code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", target, code, got)
		}
		if !wantBad && code != http.StatusOK {
			t.Fatalf("an empty parent id is a top-level caller: %d %s", code, got)
		}
	}
}
