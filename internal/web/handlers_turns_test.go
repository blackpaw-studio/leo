package web

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/consult"
	"github.com/blackpaw-studio/leo/internal/turns"
)

// fakeTurns answers every call with err, or a fixed turn.
type fakeTurns struct {
	err   error
	calls []string
}

func (f *fakeTurns) List(_ context.Context, agent string) (turns.List, error) {
	f.calls = append(f.calls, "list "+agent)
	if f.err != nil {
		return turns.List{}, f.err
	}
	return turns.List{Reason: turns.ReasonNotGit, Turns: []turns.Turn{}}, nil
}

func (f *fakeTurns) Diff(_ context.Context, agent string, seq int) (turns.TurnDiff, error) {
	return turns.TurnDiff{Seq: seq, Files: []turns.FileDiff{}}, f.err
}

func (f *fakeTurns) Undo(_ context.Context, agent string, seq int) (turns.Turn, error) {
	f.calls = append(f.calls, "undo "+agent)
	return turns.Turn{Seq: seq, Undone: true}, f.err
}

func (f *fakeTurns) Redo(_ context.Context, agent string, seq int) (turns.Turn, error) {
	f.calls = append(f.calls, "redo "+agent)
	return turns.Turn{Seq: seq}, f.err
}

func TestTurnsRoutes(t *testing.T) {
	const base = "/api/v1/agents/alpha/turns"
	for _, tc := range []struct {
		name, method, path string
		err                error
		status             int
		body               string // the response holds this
	}{
		{"list unsupported", "GET", base, nil, 200, `{"ok":true,"data":{"supported":false,"reason":"not_git","turns":[]}}`},
		{"list unknown agent", "GET", base, turns.ErrNotFound, 404, `"code":"not_found"`},
		{"diff", "GET", base + "/3/diff", nil, 200, `"data":{"seq":3,`},
		{"diff of a running turn", "GET", base + "/3/diff", turns.ErrRunning, 409, `"code":"running"`},
		{"diff unsupported", "GET", base + "/3/diff", &turns.UnsupportedError{Reason: turns.ReasonDisabled}, 422, `"data":{"reason":"disabled"}`},
		{"diff of no turn", "GET", base + "/x/diff", nil, 404, `"code":"not_found"`},
		{"undo", "POST", base + "/3/undo", nil, 200, `{"ok":true,"data":{"turn":{"seq":3,`},
		{"undo unsupported", "POST", base + "/3/undo", &turns.UnsupportedError{Reason: turns.ReasonHarness}, 422, `"code":"unsupported"`},
		{"undo the wrong turn", "POST", base + "/3/undo", turns.ErrNotUndoable, 409, `"code":"not_undoable"`},
		{"undo drifted", "POST", base + "/3/undo", &turns.DriftError{Paths: []string{"a.txt", "b/c"}}, 409, `"data":{"paths":["a.txt","b/c"]}`},
		{"undo partial", "POST", base + "/3/undo", &turns.PartialError{Paths: []string{"a.txt"}, Err: errors.New("disk full")}, 500, `"data":{"paths":["a.txt"]}`},
		{"undo failed", "POST", base + "/3/undo", errors.New("boom"), 500, `"ok":false`},
		{"redo", "POST", base + "/3/redo", nil, 200, `{"ok":true,"data":{"turn":{"seq":3,`},
		{"redo the wrong turn", "POST", base + "/3/redo", turns.ErrNotRedoable, 409, `"code":"not_redoable"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTokenSplitServer(t)
			s.turns = &fakeTurns{err: tc.err}
			w := chatRequest(t, s, tc.method, tc.path, testAPIToken, "")
			if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.body) {
				t.Errorf("got %d %s, want %d with %s", w.Code, w.Body, tc.status, tc.body)
			}
		})
	}
}

func TestTurnsErrorCodes(t *testing.T) {
	for want, err := range map[string]error{
		`"code":"drifted"`: &turns.DriftError{Paths: []string{"a"}},
		`"code":"partial"`: &turns.PartialError{Err: errors.New("x")},
	} {
		w := httptest.NewRecorder()
		writeTurnsError(w, err)
		if !strings.Contains(w.Body.String(), want) || !strings.Contains(w.Body.String(), `"paths":[`) {
			t.Errorf("%v renders as %s, want %s and a paths array", err, w.Body, want)
		}
	}
}

func TestTurnsRoutesWithoutService(t *testing.T) {
	s := newTokenSplitServer(t)
	if w := chatRequest(t, s, http.MethodGet, "/api/v1/agents/alpha/turns", testAPIToken, ""); w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
}

// Undo and redo rewrite files, so they take the operator's token alone; an
// agent reaches none of it.
func TestTurnsRoutesAuth(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "leo.yaml")
	if err := os.WriteFile(cfgPath, []byte(testConfigWithTemplatesYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(cfgPath, nil, nil, nil, &mockAgentService{}, Options{
		Port: testPort, APIToken: testAPIToken, AgentToken: testAgentToken, TrustedProxies: []string{"10.0.0.0/8"},
	})
	fake := &fakeTurns{}
	s.turns = fake
	for _, r := range []struct {
		method, path string
		sso          int
	}{
		{"GET", "/api/v1/agents/alpha/turns", 200},
		{"GET", "/api/v1/agents/alpha/turns/1/diff", 200},
		{"POST", "/api/v1/agents/alpha/turns/1/undo", 403},
		{"POST", "/api/v1/agents/alpha/turns/1/redo", 403},
	} {
		if w := chatRequest(t, s, r.method, r.path, testAgentToken, ""); w.Code != http.StatusForbidden {
			t.Errorf("%s %s with the agent token = %d, want 403", r.method, r.path, w.Code)
		}
		req := httptest.NewRequest(r.method, r.path, nil)
		req.Host, req.RemoteAddr = testHost, "10.1.2.3:1234"
		req.Header.Set("Remote-User", "alice")
		w := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(w, req)
		if w.Code != r.sso {
			t.Errorf("%s %s through SSO = %d, want %d", r.method, r.path, w.Code, r.sso)
		}
	}
	if want := []string{"list alpha"}; !reflect.DeepEqual(fake.calls, want) {
		t.Errorf("calls = %v, want %v", fake.calls, want)
	}
}

func TestAgentHookCarriesThePromptID(t *testing.T) {
	s := newHookServer(t)
	var got AgentTurn
	s.turnObserver = func(_ string, turn AgentTurn) { got = turn }
	postHook(t, s, "tok-a", `{"hook_event_name":"UserPromptSubmit","session_id":"sid-a","prompt":"hi","prompt_id":"p-1"}`)
	if got.PromptID != "p-1" || got.TurnID != "" {
		t.Errorf("turn = %+v, want prompt id p-1 and no turn id", got)
	}
}

func TestDispatchWork(t *testing.T) {
	at := func(min int) time.Time { return time.Date(2026, 12, 21, 10, min, 0, 0, time.UTC) }
	records := []consult.Record{
		{ID: "headless", Cwd: "/w", Status: consult.StatusDone, StartedAt: at(1), EndedAt: at(2)},
		{ID: "live", Cwd: "/w", Status: consult.StatusRunning, StartedAt: at(3)},
		{ID: "isolated", Cwd: "/w", Isolation: "worktree", Status: consult.StatusRunning, StartedAt: at(3)},
		{ID: "queued", Cwd: "/w", Status: consult.StatusQueued, StartedAt: at(3)},
		// Between its turns an interactive dispatch does nothing.
		{ID: "interactive", Cwd: "/i", Status: consult.StatusIdle, StartedAt: at(4), Turns: []consult.Turn{
			{StartedAt: at(4), EndedAt: at(5)},
			{StartedAt: at(6), EndedAt: at(7), Steer: true},
			{StartedAt: at(8), Queued: true},
			{StartedAt: at(9)},
		}},
		{ID: "ended mid-turn", Cwd: "/e", Status: consult.StatusFailed, StartedAt: at(1), EndedAt: at(9), Turns: []consult.Turn{{StartedAt: at(2)}}},
	}
	want := []turns.Work{
		{Cwd: "/w", From: at(1), To: at(2)},
		{Cwd: "/w", From: at(3)},
		{Cwd: "/i", From: at(4), To: at(5)},
		{Cwd: "/i", From: at(9)},
		{Cwd: "/e", From: at(2), To: at(9)},
	}
	if got := dispatchWork(records); !reflect.DeepEqual(got, want) {
		t.Errorf("work = %+v\nwant %+v", got, want)
	}
}
