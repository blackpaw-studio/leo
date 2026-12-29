package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/agent"
	"github.com/blackpaw-studio/leo/internal/codexapp"
	"github.com/blackpaw-studio/leo/internal/codexapp/apptest"
	"github.com/blackpaw-studio/leo/internal/web"
)

var _ web.CodexRouter = CodexRouter{}

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// adopted runs one adopted launch whose wrapper reports status.
func (f *codexFixture) adopted(status codexapp.Status, change ...func(*spawnSpec)) *fakeWrapper {
	f.t.Helper()
	launch := f.newLaunch()
	f.adoptable(launch.Socket())
	w := f.wrap(launch, status)
	f.spawn(append(change, adopting)...)
	return w
}

func TestCodexRouterIgnoresAgentsWithoutAppServer(t *testing.T) {
	f := newCodexFixture(t, false, "")
	f.spawn()
	r := f.sv.CodexRouter()
	for _, name := range []string{codexTestAgent, "gone"} {
		if r.Routes(name) || r.Attached(name) || r.Owns(name, "t-1") {
			t.Errorf("%s is routed", name)
		}
	}
	if err := r.Send(testCtx(t), codexTestAgent, "m-1", "hi"); !errors.Is(err, codexapp.ErrNotSent) || errors.Is(err, agent.ErrAgentNotRunning) {
		t.Errorf("Send = %v, want ErrNotSent for a running agent", err)
	}
}

// waitingCtx says when somebody waits for it.
type waitingCtx struct {
	context.Context
	waited chan struct{}
	once   sync.Once
}

func (c *waitingCtx) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waited) })
	return c.Context.Done()
}

// A restart takes seconds to reap the old launch before there is a next one.
// Pasting meanwhile would type into the next TUI behind the app-server's back.
func TestCodexRouterSendDuringAStopWaitsForTheNextLaunch(t *testing.T) {
	f := newCodexFixture(t, true, "")
	old := f.adopted(usedThread("t-1"))
	oldSent := old.sends(accept)
	f.settled()
	slot := f.slot()
	stopped := make(chan error, 1)
	go func() { stopped <- f.sv.StopAgent(codexTestAgent, false) }() // held up by old's lock
	slot.awaitStopped(t)

	ctx := &waitingCtx{Context: testCtx(t), waited: make(chan struct{})}
	result := make(chan error, 1)
	go func() { result <- f.sv.CodexRouter().Send(ctx, codexTestAgent, "m-1", "hi") }()
	select {
	case <-ctx.waited:
	case err := <-result:
		t.Fatalf("Send = %v while the old launch was being reaped", err)
	}
	_ = old.lock.Close()
	if err := receive(t, stopped, "the stop"); err != nil {
		t.Fatal(err)
	}
	f.spawn()
	launch := f.launched(1)
	w := f.wrap(launch, codexapp.Status{})
	sent := w.sends(accept)
	if err := launch.WriteStatus(usedThread("t-1")); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, sent, "the message"); got != (sentMessage{"m-1", "hi"}) {
		t.Errorf("sent %+v", got)
	}
	if err := receive(t, result, "Send to return"); err != nil {
		t.Errorf("Send = %v", err)
	}
	none(t, sent, "sent twice")
	none(t, oldSent, "sent to the old launch")
}

func (s *codexSlot) awaitStopped(t *testing.T) {
	t.Helper()
	for {
		s.mu.Lock()
		err, changed := s.err, s.changed
		s.mu.Unlock()
		if errors.Is(err, errCodexStopped) {
			return
		}
		receive(t, changed, "the slot to change")
	}
}

func TestCodexRouterSendToAnAgentThatStaysDown(t *testing.T) {
	f := newCodexFixture(t, true, "")
	w := f.adopted(usedThread("t-1"))
	f.settled()
	_ = w.lock.Close()
	if err := f.sv.StopAgent(codexTestAgent, false); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := f.sv.CodexRouter().Send(ctx, codexTestAgent, "m-1", "hi")
	if !errors.Is(err, codexapp.ErrNotSent) || !errors.Is(err, agent.ErrAgentNotRunning) {
		t.Errorf("Send = %v, want ErrNotSent and ErrAgentNotRunning", err)
	}
}

// A message sent right after the spawn waits for the session, through a launch
// that dies before it could take anything.
func TestCodexRouterSendWaitsForTheSession(t *testing.T) {
	f := newCodexFixture(t, true, "")
	f.spawn()
	r := f.sv.CodexRouter()
	if !r.Routes(codexTestAgent) {
		t.Fatal("a just-spawned agent is not routed")
	}
	result := make(chan error, 1)
	go func() { result <- r.Send(testCtx(t), codexTestAgent, "m-1", "hi") }()
	f.launched(1)
	f.crash()
	second := f.launched(2)
	w := f.wrap(second, codexapp.Status{})
	sent := w.sends(accept)
	if err := second.WriteStatus(usedThread("t-1")); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, sent, "the message"); got != (sentMessage{"m-1", "hi"}) {
		t.Errorf("sent %+v", got)
	}
	if err := receive(t, result, "Send to return"); err != nil {
		t.Errorf("Send = %v", err)
	}
	if !r.Attached(codexTestAgent) || !r.Owns(codexTestAgent, "t-1") || r.Owns(codexTestAgent, "t-foreign") {
		t.Error("the attached session is not reported as the agent's")
	}
}

func TestCodexRouterSendToADirectLaunch(t *testing.T) {
	f := newCodexFixture(t, true, "")
	f.adopted(codexapp.Status{Mode: codexapp.ModeDirect, Reason: "test"})
	r := f.sv.CodexRouter()
	if err := r.Send(testCtx(t), codexTestAgent, "m-1", "hi"); !errors.Is(err, codexapp.ErrNotSent) {
		t.Errorf("Send = %v, want ErrNotSent", err)
	}
	if r.Attached(codexTestAgent) {
		t.Error("a direct launch counts as attached")
	}
}

// Attached is asked by hooks, which can arrive before an adopted session is up.
func TestCodexRouterKnowsAnUnsettledLaunchFromItsStatus(t *testing.T) {
	f := newCodexFixture(t, true, "")
	launch := f.newLaunch()
	id := newProcIdentity(codexTestAgent, nil)
	id.codex = newCodexSlot()
	f.sv.identities[codexTestAgent] = id
	run := f.sv.newCodexRun(id, launch, true) // never started, so never settled
	id.codex.put(run, nil)
	t.Cleanup(run.close)
	r := f.sv.CodexRouter()
	if r.Attached(codexTestAgent) {
		t.Error("attached before the wrapper reported anything")
	}
	if err := launch.WriteStatus(usedThread("t-1")); err != nil {
		t.Fatal(err)
	}
	if !r.Attached(codexTestAgent) {
		t.Error("an app-server launch is not attached until its session settles")
	}
}

func TestCodexRouterReadyWaitsForTheRestore(t *testing.T) {
	f := newCodexFixture(t, true, "")
	r := f.sv.CodexRouter()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.Ready(cancelled, codexTestAgent); !errors.Is(err, context.Canceled) {
		t.Fatalf("Ready before the restore = %v, want it to wait for ctx", err)
	}
	ready := make(chan error, 1)
	go func() { ready <- r.Ready(testCtx(t), codexTestAgent) }()
	f.adopted(usedThread("t-1"))
	f.sv.MarkRestored()
	if err := receive(t, ready, "Ready"); err != nil {
		t.Errorf("Ready = %v", err)
	}
}

func TestCodexRouterReadyGivesUpOnAnAgentThatIsNotComingUp(t *testing.T) {
	f := newCodexFixture(t, true, "")
	f.sv.MarkRestored()
	r := f.sv.CodexRouter()
	if err := r.Ready(testCtx(t), codexTestAgent); !errors.Is(err, errCodexStopped) {
		t.Errorf("Ready for a stopped agent = %v", err)
	}
	f.adopted(codexapp.Status{Mode: codexapp.ModeDirect, Reason: "test"})
	if err := r.Ready(testCtx(t), codexTestAgent); !errors.Is(err, errCodexDirect) {
		t.Errorf("Ready for a direct launch = %v", err)
	}
}

// Registering reads the turns once, for what ended before anyone listened.
func TestCodexRouterReportsTurnsUnderTheAgentsCurrentName(t *testing.T) {
	f := newCodexFixture(t, true, "")
	w := f.adopted(usedThread("t-1"))
	w.srv.Handle("thread/turns/list", func(c apptest.Call) {
		c.Reply(map[string]any{"data": []codexapp.Turn{{ID: "turn-1", Status: codexapp.TurnCompleted}}})
	})
	f.settled()
	f.sv.mu.RLock()
	f.sv.identities[codexTestAgent].rename("renamed")
	f.sv.mu.RUnlock()
	type report struct{ agent, thread string }
	reports := make(chan report, 16)
	f.sv.CodexRouter().OnTurns(func(agent string, turns codexapp.ThreadTurns) {
		reports <- report{agent, turns.Thread}
	})
	if got := receive(t, reports, "the turns"); got != (report{"renamed", "t-1"}) {
		t.Errorf("reported %+v", got)
	}
}
