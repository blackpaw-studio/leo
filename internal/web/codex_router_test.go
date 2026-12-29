package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/agent"
	"github.com/blackpaw-studio/leo/internal/agentstore"
	"github.com/blackpaw-studio/leo/internal/chat"
	"github.com/blackpaw-studio/leo/internal/codexapp"
	"github.com/blackpaw-studio/leo/internal/harness"
	"github.com/blackpaw-studio/leo/internal/harness/codex"
	"github.com/blackpaw-studio/leo/internal/tmux"
)

type codexSend struct {
	id, text string
	settle   time.Duration // how long the sender gave the session to come up
}

// fakeCodexRouter stands in for the supervisor: the named agent runs behind an
// app-server, and every send to it comes to result.
type fakeCodexRouter struct {
	agent    string
	attached bool
	owned    string // a thread the agent's app-server knows
	result   error
	results  []error // what each send comes to in turn, before result

	mu       sync.Mutex
	sends    []codexSend
	onTurns  func(string, codexapp.ThreadTurns)
	onWarn   func(agent, text string)
	readyErr error
	located  bool
}

func (r *fakeCodexRouter) Routes(name string) bool   { return name == r.agent }
func (r *fakeCodexRouter) Attached(name string) bool { return r.attached && name == r.agent }
func (r *fakeCodexRouter) Owns(name, thread string) bool {
	return name == r.agent && thread != "" && thread == r.owned
}

func (r *fakeCodexRouter) Send(ctx context.Context, _, id, text string) error {
	deadline, _ := ctx.Deadline()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sends = append(r.sends, codexSend{id: id, text: text, settle: time.Until(deadline)})
	if n := len(r.sends); n <= len(r.results) {
		return r.results[n-1]
	}
	return r.result
}

func (r *fakeCodexRouter) Ready(context.Context, string) error { return r.readyErr }
func (r *fakeCodexRouter) Locate(context.Context, string, string) (bool, error) {
	return r.located, nil
}

func (r *fakeCodexRouter) OnTurns(fn func(string, codexapp.ThreadTurns)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onTurns = fn
}

func (r *fakeCodexRouter) OnWarning(fn func(agent, text string)) { r.onWarn = fn }

func (r *fakeCodexRouter) sent() []codexSend {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]codexSend(nil), r.sends...)
}

const codexWorker = "codex-worker"

var (
	errTestNotSent = fmt.Errorf("%w: refused", codexapp.ErrNotSent)
	errTestUnknown = fmt.Errorf("%w: dropped", codexapp.ErrDeliveryUnknown)
	errTestDown    = fmt.Errorf("%w: %w", codexapp.ErrNotSent, agent.ErrAgentNotRunning)
)

// newCodexServer has one live codex agent, whose driver records pastes.
func newCodexServer(t *testing.T, router *fakeCodexRouter) (*Server, *mockAgentService, *fakeTurnsDriver) {
	t.Helper()
	drv := registerFakeTurnsHarness()
	drv.mu.Lock()
	drv.injects, drv.result, drv.err, drv.inject = nil, nil, nil, nil
	drv.mu.Unlock()
	t.Cleanup(func() { drv.mu.Lock(); defer drv.mu.Unlock(); drv.inject = nil })
	s, _, svc := newTestServerWithAgents(t)
	if router != nil {
		s.codex = router
	}
	svc.handles = map[string]resolvedHandle{codexWorker: {
		harnessName: fakeTurnsHarnessName,
		handle:      harness.SessionHandle{Name: codexWorker, TmuxSession: agent.SessionName(codexWorker)},
	}}
	s.processes.(*mockProcesses).states[codexWorker] = ProcessStateInfo{Name: codexWorker, Status: "running"}
	return s, svc, drv
}

// dormantUntilStarted stops the worker: like a real stopped record, it
// resolves to nothing until it is started.
func dormantUntilStarted(s *Server, svc *mockAgentService) {
	handles := svc.handles
	svc.handles = nil
	delete(s.processes.(*mockProcesses).states, codexWorker)
	svc.wakeableNames = map[string]bool{codexWorker: true}
	s.agentSvc = startableAgents{mockAgentService: svc, started: func() { svc.handles = handles }}
}

type startableAgents struct {
	*mockAgentService
	started func()
}

func (a startableAgents) Start(string) error { a.started(); return nil }

func (d *fakeTurnsDriver) pasted() []fakeInjectCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]fakeInjectCall(nil), d.injects...)
}

func postMessage(t *testing.T, s *Server, body string) (int, apiResponse) {
	t.Helper()
	req := httptest.NewRequest("POST", "/web/agent/"+codexWorker+"/message", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(w, req)
	var resp apiResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding %s: %v", w.Body, err)
	}
	return w.Code, resp
}

func TestCodexMessageOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		result   error
		attached bool
		status   int
		code     string
		pastes   int
	}{
		{"sent", nil, true, http.StatusOK, "", 0},
		{"not sent", errTestNotSent, true, http.StatusOK, "", 1},
		{"still starting", fmt.Errorf("%w: %w", codexapp.ErrNotSent, context.DeadlineExceeded), false, http.StatusOK, "", 1},
		{"unknown", errTestUnknown, true, http.StatusGatewayTimeout, "delivery_unknown", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := &fakeCodexRouter{agent: codexWorker, attached: tc.attached, result: tc.result}
			s, _, drv := newCodexServer(t, router)
			status, resp := postMessage(t, s, `{"text":"hi","from":"peer"}`)
			if status != tc.status || resp.Code != tc.code {
				t.Errorf("answered %d %q (%s), want %d %q", status, resp.Code, resp.Error, tc.status, tc.code)
			}
			sends := router.sent()
			if len(sends) != 1 || sends[0].text != "hi" || !strings.HasPrefix(sends[0].id, "agent-") {
				t.Errorf("sends = %+v", sends)
			}
			// The rest of the 30 s write timeout is for the send itself.
			if len(sends) == 1 && (sends[0].settle <= 0 || sends[0].settle > 12*time.Second) {
				t.Errorf("waited up to %s for the session", sends[0].settle)
			}
			pastes := drv.pasted()
			if len(pastes) != tc.pastes {
				t.Fatalf("pasted %d times, want %d", len(pastes), tc.pastes)
			}
			if len(pastes) == 1 && pastes[0].handle.SessionIDTracked != tc.attached {
				t.Errorf("SessionIDTracked = %v, want %v", pastes[0].handle.SessionIDTracked, tc.attached)
			}
			if tc.code != "" && !strings.Contains(resp.Error, "do not re-send without checking") {
				t.Errorf("error = %q", resp.Error)
			}
		})
	}
}

func TestCodexMessageFromAPersonHasItsOwnID(t *testing.T) {
	router := &fakeCodexRouter{agent: codexWorker, attached: true}
	s, _, _ := newCodexServer(t, router)
	postMessage(t, s, `{"text":"one"}`)
	postMessage(t, s, `{"text":"one"}`)
	sends := router.sent()
	if len(sends) != 2 || !strings.HasPrefix(sends[0].id, "web-") || sends[0].id == sends[1].id {
		t.Errorf("sends = %+v, want two different web- ids", sends)
	}
}

// With the setting off nothing goes to the router, and the paste is the same
// call as with no router at all.
func TestCodexMessageWithoutAppServerIsPastedAsBefore(t *testing.T) {
	router := &fakeCodexRouter{agent: "someone-else", attached: true}
	var got [2]fakeInjectCall
	for i, r := range []*fakeCodexRouter{nil, router} {
		s, _, drv := newCodexServer(t, r)
		if status, resp := postMessage(t, s, `{"text":"hi"}`); status != http.StatusOK {
			t.Fatalf("answered %d %s", status, resp.Error)
		}
		pastes := drv.pasted()
		if len(pastes) != 1 {
			t.Fatalf("pasted %d times", len(pastes))
		}
		got[i] = pastes[0]
	}
	if fmt.Sprintf("%+v", got[0]) != fmt.Sprintf("%+v", got[1]) {
		t.Errorf("pasted %+v, before %+v", got[1], got[0])
	}
	if n := len(router.sent()); n != 0 {
		t.Errorf("%d sends reached the router", n)
	}
}

// Waking an agent and chatting with it are unchanged too: the router is there,
// but the agent is not its.
func TestCodexDeliveriesWithoutAppServerAreUnchanged(t *testing.T) {
	type result struct {
		status   int
		captured [2]bool // chat to the live and to the dormant agent
		pasted   string
	}
	var got [2]result
	for i, router := range []*fakeCodexRouter{nil, {agent: "someone-else", attached: true}} {
		var pasted []string
		start := func() (*Server, *mockAgentService, *fakeTurnsDriver) {
			s, svc, drv := newCodexServer(t, router)
			s.injectPrompt = func(_ context.Context, session, body string) error {
				pasted = append(pasted, session+"|"+body)
				return nil
			}
			return s, svc, drv
		}
		s, svc, _ := start()
		dormantUntilStarted(s, svc)
		done := make(chan struct{})
		s.afterWakeDelivery = func() { close(done) }
		got[i].status, _ = postMessage(t, s, `{"text":"wake"}`)
		<-done
		for j, live := range []bool{true, false} {
			s, svc, drv := start()
			if !live {
				dormantUntilStarted(s, svc)
			}
			var err error
			if got[i].captured[j], err = (chatDeliverer{s}).Deliver(context.Background(), codexWorker, "chat", "chat-1", func() {}); err != nil {
				t.Fatal(err)
			}
			for _, call := range drv.pasted() {
				pasted = append(pasted, fmt.Sprintf("%+v", call))
			}
		}
		if len(pasted) != 3 {
			t.Errorf("pasted %q, want three pastes", pasted)
		}
		got[i].pasted = strings.Join(pasted, "\n")
		if router != nil && len(router.sent()) != 0 {
			t.Errorf("the router was given %+v", router.sent())
		}
	}
	if got[0] != got[1] {
		t.Errorf("with a router %+v, without %+v", got[1], got[0])
	}
}

// A sender that has gone may send again: nothing is typed behind its back.
func TestCodexMessageIsNotPastedOnceTheSenderHasGone(t *testing.T) {
	router := &fakeCodexRouter{agent: codexWorker, result: errTestNotSent}
	s, _, drv := newCodexServer(t, router)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if out := s.messageAgent(ctx, codexWorker, "peer", "hi"); out.err == "" {
		t.Error("a message nobody took was reported delivered")
	}
	if pastes := drv.pasted(); len(pastes) != 0 {
		t.Errorf("pasted %+v", pastes)
	}
}

func TestCodexWakeOnMessage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result error
		pastes int
	}{{"sent", nil, 0}, {"not sent", errTestNotSent, 1}, {"unknown", errTestUnknown, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			router := &fakeCodexRouter{agent: codexWorker, attached: true, result: tc.result}
			s, svc, drv := newCodexServer(t, router)
			dormantUntilStarted(s, svc)
			s.injectPrompt = func(context.Context, string, string) error {
				t.Error("a codex agent was pasted into with claude's prompt")
				return nil
			}
			done := make(chan struct{})
			s.afterWakeDelivery = func() { close(done) }

			if status, resp := postMessage(t, s, `{"text":"hi"}`); status != http.StatusAccepted {
				t.Fatalf("answered %d %s", status, resp.Error)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("the delivery never finished")
			}
			sends := router.sent()
			if len(sends) != 1 || sends[0].settle <= 12*time.Second || sends[0].settle > time.Minute {
				t.Errorf("sends = %+v, want one that waits up to a minute", sends)
			}
			if n := len(drv.pasted()); n != tc.pastes {
				t.Errorf("pasted %d times, want %d", n, tc.pastes)
			}
		})
	}
}

func TestCodexChatDelivery(t *testing.T) {
	for _, live := range []bool{true, false} {
		for _, tc := range []struct {
			name     string
			result   error
			captured bool
			unknown  bool
			pastes   int
		}{
			{"sent", nil, true, false, 0},
			{"not sent", errTestNotSent, false, false, 1},
			{"unknown", errTestUnknown, true, true, 0},
		} {
			t.Run(fmt.Sprintf("%s live=%v", tc.name, live), func(t *testing.T) {
				router := &fakeCodexRouter{agent: codexWorker, attached: true, result: tc.result}
				s, svc, drv := newCodexServer(t, router)
				if !live {
					dormantUntilStarted(s, svc)
				}
				captured, err := chatDeliverer{s}.Deliver(context.Background(), codexWorker, "[Leo Chat] hi", "chat-1", func() {})
				if captured != tc.captured || errors.Is(err, chat.ErrDeliveryUnknown) != tc.unknown || (err != nil) != tc.unknown {
					t.Errorf("Deliver = %v, %v", captured, err)
				}
				if sends := router.sent(); len(sends) != 1 || sends[0].id != "chat-1" {
					t.Errorf("sends = %+v", sends)
				}
				if n := len(drv.pasted()); n != tc.pastes {
					t.Errorf("pasted %d times, want %d", n, tc.pastes)
				}
			})
		}
	}
}

// A paste retries a missing session for a minute, so one to an agent that is
// down would be typed into whatever comes up next.
func TestCodexMessageToAnAgentThatWentDownIsNotPasted(t *testing.T) {
	router := &fakeCodexRouter{agent: codexWorker, result: errTestDown}
	s, _, drv := newCodexServer(t, router)
	status, resp := postMessage(t, s, `{"text":"hi"}`)
	if status != http.StatusServiceUnavailable || resp.Code != "" {
		t.Errorf("answered %d %q %s", status, resp.Code, resp.Error)
	}
	if pastes := drv.pasted(); len(pastes) != 0 {
		t.Errorf("pasted %+v", pastes)
	}
}

func TestCodexChatStartsAnAgentThatWentDown(t *testing.T) {
	for _, tc := range []struct {
		name     string
		second   error
		captured bool
	}{{"and sends again", nil, true}, {"and it goes down again", errTestDown, false}} {
		t.Run(tc.name, func(t *testing.T) {
			router := &fakeCodexRouter{agent: codexWorker, attached: true, results: []error{errTestDown, tc.second}}
			s, svc, drv := newCodexServer(t, router)
			starts := 0
			s.agentSvc = startableAgents{mockAgentService: svc, started: func() { starts++ }}
			announced := false
			captured, err := chatDeliverer{s}.Deliver(context.Background(), codexWorker, "[Leo Chat] hi", "chat-1", func() { announced = true })
			if captured != tc.captured || (err == nil) != tc.captured || errors.Is(err, chat.ErrDeliveryUnknown) {
				t.Errorf("Deliver = %v, %v", captured, err)
			}
			if starts != 1 || !announced {
				t.Errorf("started %d times, announced %v", starts, announced)
			}
			if sends := router.sent(); len(sends) != 2 || sends[0].id != "chat-1" || sends[1].id != "chat-1" {
				t.Errorf("sends = %+v, want the same message twice", sends)
			}
			if pastes := drv.pasted(); len(pastes) != 0 {
				t.Errorf("pasted %+v", pastes)
			}
		})
	}
}

// codexHTTPWaits shrinks what an HTTP message may take.
func codexHTTPWaits(t *testing.T, total, grace time.Duration) {
	t.Helper()
	wait, orig := codexHTTPWait, codexPasteGrace
	codexHTTPWait.total, codexPasteGrace = total, grace
	t.Cleanup(func() { codexHTTPWait, codexPasteGrace = wait, orig })
}

func (d *fakeTurnsDriver) onInject(fn func(context.Context) error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.inject = fn
}

// The answer must go out inside the server's 30 s write timeout: a sender that
// does not get one sends again.
func TestCodexPasteOverHTTPSharesTheRequestsDeadline(t *testing.T) {
	const writeTimeout = 30 * time.Second
	if most := codexHTTPWait.total + codexPasteGrace; most >= writeTimeout {
		t.Errorf("a message can take %s of the %s write timeout", most, writeTimeout)
	}
	for _, tc := range []struct {
		name   string
		routed string // the agent the router knows
		want   time.Duration
	}{{"app-server", codexWorker, codexHTTPWait.total}, {"plain codex", "someone-else", nonClaudeInjectTimeout}} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, drv := newCodexServer(t, &fakeCodexRouter{agent: tc.routed, result: errTestNotSent})
			var left time.Duration
			drv.onInject(func(ctx context.Context) error {
				deadline, _ := ctx.Deadline()
				left = time.Until(deadline)
				return nil
			})
			postMessage(t, s, `{"text":"hi"}`)
			const slack = 10 * time.Second // whatever the host took to get here
			if left > tc.want || left < tc.want-slack {
				t.Errorf("the paste had %s, want about %s", left, tc.want)
			}
		})
	}
}

func TestCodexPasteOverHTTPRunningOutOfTime(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	for _, tc := range []struct {
		name   string
		grace  time.Duration
		inject func(context.Context) error
		status int
		code   string
	}{
		{"before the paste", time.Minute, func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }, http.StatusServiceUnavailable, ""},
		{"during the paste", time.Millisecond, func(context.Context) error { <-release; return nil }, http.StatusGatewayTimeout, "delivery_unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			codexHTTPWaits(t, 20*time.Millisecond, tc.grace)
			s, _, drv := newCodexServer(t, &fakeCodexRouter{agent: codexWorker, result: errTestNotSent})
			drv.onInject(tc.inject)
			if status, resp := postMessage(t, s, `{"text":"hi"}`); status != tc.status || resp.Code != tc.code {
				t.Errorf("answered %d %q (%s), want %d %q", status, resp.Code, resp.Error, tc.status, tc.code)
			}
		})
	}
}

func TestCodexPasteThatFailsHalfwayIsUnknown(t *testing.T) {
	s, _, drv := newCodexServer(t, &fakeCodexRouter{agent: codexWorker, result: errTestNotSent})
	drv.onInject(func(context.Context) error { return fmt.Errorf("enter: %w", tmux.ErrMayHavePasted) })
	if status, resp := postMessage(t, s, `{"text":"hi"}`); status != http.StatusGatewayTimeout || resp.Code != "delivery_unknown" {
		t.Errorf("answered %d %q (%s)", status, resp.Code, resp.Error)
	}
}

// Whether an agent can ever be asked is judged from its record: before the
// restore nothing is running yet.
func TestCodexChatLocatorIsJudgedFromTheRecord(t *testing.T) {
	router := &fakeCodexRouter{agent: "on", located: true, readyErr: errors.New("not coming up")}
	s, _, _ := newCodexServer(t, router)
	home := filepath.Dir(s.configPath)
	on := map[string]string{codex.AppServerEnv: "1"}
	for _, rec := range []agentstore.Record{
		{Name: "on", Harness: "codex", Env: on, Stopped: true},
		{Name: "off", Harness: "codex"},
		{Name: "claude", Env: on},
	} {
		if err := agentstore.Save(home, rec); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"off", "claude", "gone"} {
		if l := s.codexLocator(name); l != nil {
			t.Errorf("%s can never be asked, but has a locator", name)
		}
	}
	l := s.codexLocator("on")
	if l == nil {
		t.Fatal("a stopped app-server agent has no locator")
	}
	if err := l.Ready(context.Background()); !errors.Is(err, router.readyErr) {
		t.Errorf("Ready = %v", err)
	}
	if found, err := l.Locate(context.Background(), "chat-1"); !found || err != nil {
		t.Errorf("Locate = %v, %v", found, err)
	}
}

// nil tells chat the agent can never be asked, and may lead it to say "send it
// again". Not knowing is no ground for that.
func TestCodexChatLocatorExistsWhenTheRecordCannotBeRead(t *testing.T) {
	s, _, _ := newCodexServer(t, &fakeCodexRouter{agent: "on"})
	path := agentstore.FilePath(filepath.Dir(s.configPath))
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if s.codexLocator("on") == nil {
		t.Error("no locator while the agent store cannot be read")
	}
}
