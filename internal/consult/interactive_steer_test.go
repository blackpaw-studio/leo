package consult

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/blackpaw-studio/leo/internal/config"
)

// steeringFakeRuntime is a runtime that can steer: it records the text it was
// handed and leaves the steer unseen unless ackSteer arms it.
type steeringFakeRuntime struct {
	*fakeInteractiveRuntime
	smu      sync.Mutex
	steered  []string
	steerErr error
	ackSteer bool
	// runtimeAck has the runtime ack the steer itself, as a bridge does.
	runtimeAck bool
	// beforeSteer runs as the pane is handed the text.
	beforeSteer func()
	// frame, when set, frames a message as a live bridge would.
	frame func(string) string
}

func (r *steeringFakeRuntime) Steer(_ context.Context, _ string, text string, arm func() error) (bool, error) {
	if r.beforeSteer != nil {
		r.beforeSteer()
	}
	r.smu.Lock()
	defer r.smu.Unlock()
	r.steered = append(r.steered, text)
	if r.steerErr != nil {
		return false, r.steerErr
	}
	if r.ackSteer || r.runtimeAck {
		if err := arm(); err != nil {
			return false, err
		}
	}
	return r.runtimeAck, nil
}

func (r *steeringFakeRuntime) FrameMessage(_ string, message string) string {
	if r.frame == nil {
		return message
	}
	return r.frame(message)
}

func (r *steeringFakeRuntime) steers() []string {
	r.smu.Lock()
	defer r.smu.Unlock()
	return append([]string(nil), r.steered...)
}

// startRunning starts an interactive dispatch on template and reports its
// opening turn started, so the run reads running.
func startRunning(t *testing.T, cfg *config.Config, template string) (*Dispatcher, *steeringFakeRuntime, string) {
	t.Helper()
	return startRunningOn(t, NewDispatcher(newFakeRecorder()), cfg, template)
}

func startRunningOn(t *testing.T, d *Dispatcher, cfg *config.Config, template string) (*Dispatcher, *steeringFakeRuntime, string) {
	t.Helper()
	rt := &steeringFakeRuntime{fakeInteractiveRuntime: &fakeInteractiveRuntime{arm: true, empty: true}}
	d.SetInteractiveRuntime(rt)
	started, err := d.Start(context.Background(), cfg, Request{Template: template, Prompt: "x", Cwd: t.TempDir(), Mode: ModeInteractive})
	if err != nil {
		t.Fatal(err)
	}
	_ = d.Report(started.ID, hook(t, "UserPromptSubmit", "a"))
	if rec, _ := d.Get(started.ID); rec.Status != StatusRunning {
		t.Fatalf("setup: status = %s, want running", rec.Status)
	}
	return d, rt, started.ID
}

func TestSendGateMatrix(t *testing.T) {
	steerTo := func(harness string) func(*testing.T, *Dispatcher, *steeringFakeRuntime, string) {
		return func(t *testing.T, d *Dispatcher, rt *steeringFakeRuntime, id string) {
			res, err := d.Send(context.Background(), id, "go left")
			if err != nil {
				t.Fatalf("send: %v", err)
			}
			if res.SteeredInto != id+"#1" || len(rt.steers()) != 1 {
				t.Fatalf("result = %+v, steers = %v; want a steer into %s#1", res, rt.steers(), id)
			}
		}
	}
	refused := func(want string) func(*testing.T, *Dispatcher, *steeringFakeRuntime, string) {
		return func(t *testing.T, d *Dispatcher, rt *steeringFakeRuntime, id string) {
			_, err := d.Send(context.Background(), id, "go left")
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("send error = %v, want it to contain %q", err, want)
			}
			// The run's own opening prompt may still be on its way in.
			rt.mu.Lock()
			injected := strings.Join(rt.injected, "\n")
			rt.mu.Unlock()
			if len(rt.steers()) != 0 || strings.Contains(injected, "go left") {
				t.Fatalf("a refused send reached the pane: steers %v, injected %q", rt.steers(), injected)
			}
		}
	}
	// mutate puts the started, running claude run into the row's state.
	cases := []struct {
		name     string
		template string
		mutate   func(*runState)
		check    func(*testing.T, *Dispatcher, *steeringFakeRuntime, string)
	}{
		{name: "running claude steers", template: "claude", check: steerTo("claude")},
		{name: "running codex refuses", template: "codex", check: refused("dispatch is running; steering is not supported for codex")},
		{name: "running pi refuses", template: "pi", check: refused("dispatch is running; steering is not supported for pi")},
		{name: "running antigravity refuses", template: "antigravity", check: refused("dispatch is running; steering is not supported for antigravity")},
		{name: "needs_input keeps its refusal", template: "claude", check: refused("waiting on a permission decision"), mutate: func(s *runState) {
			s.record.Status = StatusNeedsInput
			s.record.NeedsInput = &NeedsInput{Tool: "Bash", Summary: "rm", RequestID: "r1"}
		}},
		{name: "waiting keeps its refusal", template: "claude", check: refused("waiting on background work"), mutate: func(s *runState) {
			s.record.Status = StatusWaiting
		}},
		{name: "queued for a slot keeps its refusal", template: "claude", check: refused("queued for a concurrency slot"), mutate: func(s *runState) {
			s.awaitingSlot = true
		}},
		{name: "releasing keeps its refusal", template: "claude", check: refused("dispatch is being released"), mutate: func(s *runState) {
			s.releasing = true
		}},
		{name: "start-pending only keeps the running refusal", template: "claude", check: refused("dispatch is running"), mutate: func(s *runState) {
			// A sent turn the session has not been seen to start: nothing is
			// working to steer.
			s.record.Turns[0].Source, s.record.Turns[0].Delivered = TurnSourceOrchestrator, false
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, rt, id := startRunning(t, testConfig(), tc.template)
			if tc.mutate != nil {
				d.mu.Lock()
				tc.mutate(d.runs[id])
				d.mu.Unlock()
			}
			tc.check(t, d, rt, id)
		})
	}
}

func TestSendGateIdleIsAFollowUp(t *testing.T) {
	d, rt, id := startRunning(t, testConfig(), "claude")
	_ = d.Report(id, hook(t, "Stop", "a"))
	rt.ackSteer = true
	res, err := d.Send(context.Background(), id, "next")
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := d.Get(id)
	rt.mu.Lock()
	injected := append([]string(nil), rt.injected...)
	rt.mu.Unlock()
	if res.SteeredInto != "" || turnByID(rec, res.TurnID).Steer || len(rt.steers()) != 0 || len(injected) == 0 || !strings.Contains(injected[len(injected)-1], "next") {
		t.Fatalf("idle send = %+v, steers %v, injected %v; want an ordinary follow-up", res, rt.steers(), injected)
	}
}

func TestSendGateHeadlessRunningRefusal(t *testing.T) {
	d := NewDispatcher(NewFileRecorder(t.TempDir()))
	state := &runState{record: Record{ID: "d-x", Mode: ModeHeadless, Status: StatusRunning, Template: "claude", Harness: "claude", Cwd: t.TempDir()}, done: make(chan struct{})}
	d.runs[state.record.ID] = state
	_, err := d.SendWithConfig(context.Background(), testConfig(), "d-x", "next")
	if err == nil || !strings.Contains(err.Error(), "dispatch is running; steering is not supported for headless dispatches") {
		t.Fatalf("error = %v", err)
	}
}

func TestSteerOneUnseenPerRun(t *testing.T) {
	d, rt, id := startRunning(t, testConfig(), "claude")
	first, err := d.Send(context.Background(), id, "first")
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.Send(context.Background(), id, "second")
	if err == nil || !strings.Contains(err.Error(), "a steer is already pending; wait and retry") {
		t.Fatalf("second steer error = %v", err)
	}
	if got := rt.steers(); len(got) != 1 {
		t.Fatalf("steers = %v, want only the first", got)
	}
	rec, _ := d.Get(id)
	if len(rec.Turns) != 2 {
		t.Fatalf("turns = %d, want the refused steer to open none", len(rec.Turns))
	}
	// Once the first is seen to enter, the next is accepted.
	d.mu.Lock()
	d.deliverTurnLocked(d.runs[id], first.TurnID, "")
	d.mu.Unlock()
	if _, err := d.Send(context.Background(), id, "second"); err != nil {
		t.Fatalf("steer after the first was delivered: %v", err)
	}
}

func TestSteerDoesNotLoseUndeliveredTurns(t *testing.T) {
	d, rt, id := startRunning(t, testConfig(), "claude")
	// An orchestrator turn sent earlier that the session has not been seen to
	// start stays open: a steer overtakes nothing.
	d.mu.Lock()
	s := d.runs[id]
	earlier := d.appendTurnLocked(s, TurnSourceOrchestrator, "earlier", false).TurnID
	d.mu.Unlock()
	if _, err := d.Send(context.Background(), id, "steer"); err != nil {
		t.Fatal(err)
	}
	rec, _ := d.Get(id)
	if got := turnByID(rec, earlier); got.Outcome != "" {
		t.Fatalf("earlier turn = %+v, want it still open", got)
	}
	if len(rt.steers()) != 1 {
		t.Fatalf("steers = %v", rt.steers())
	}
}

func TestSteerTakesNoSlot(t *testing.T) {
	one := 1
	cfg := testConfig()
	cfg.Defaults.Dispatch.MaxConcurrent = &one
	d, rt, id := startRunning(t, cfg, "claude")
	before, waiting := d.slots.InUse(), d.slots.Waiting()
	res, err := d.Send(context.Background(), id, "steer")
	if err != nil {
		t.Fatal(err)
	}
	if res.Queued || d.slots.InUse() != before || d.slots.Waiting() != waiting {
		t.Fatalf("steer = %+v, slots in use %d -> %d, waiting %d -> %d; want the held slot reused", res, before, d.slots.InUse(), waiting, d.slots.Waiting())
	}
	rec, _ := d.Get(id)
	if turn := turnByID(rec, res.TurnID); turn.SlotHeld || turn.Queued {
		t.Fatalf("steer turn = %+v, want no slot and not queued", turn)
	}
	if len(rt.steers()) != 1 {
		t.Fatalf("steers = %v", rt.steers())
	}
}

func TestSteerResultNamesSteeredTurn(t *testing.T) {
	d, _, id := startRunning(t, testConfig(), "claude")
	res, err := d.Send(context.Background(), id, "steer")
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := d.Get(id)
	turn := turnByID(rec, res.TurnID)
	if res.TurnID != id+"#2" || res.SteeredInto != id+"#1" || !turn.Steer || turn.SteeredInto != id+"#1" || turn.Source != TurnSourceOrchestrator {
		t.Fatalf("result = %+v, turn = %+v; want its own #2 id steered into #1", res, turn)
	}
}

func TestUndeliveredSteerKeepsStatusRunning(t *testing.T) {
	d, _, id := startRunning(t, testConfig(), "claude")
	res, err := d.Send(context.Background(), id, "steer")
	if err != nil {
		t.Fatal(err)
	}
	// With the steered turn gone, the unseen steer is the run's only open
	// turn: it holds no slot, but that must not read as waiting for one.
	d.mu.Lock()
	s := d.runs[id]
	d.closeTurnLocked(s, id+"#1", TurnFinished, "")
	status, startPending := s.record.Status, startPendingLocked(s)
	steerOpen := turnByID(s.record, res.TurnID).Outcome == ""
	d.mu.Unlock()
	if !steerOpen || status != StatusRunning || startPending {
		t.Fatalf("steer open = %v, status = %s, start pending = %v; want an open steer, running, not start-pending", steerOpen, status, startPending)
	}
}

func TestQueuedFollowUpRuleUnaffected(t *testing.T) {
	one := 1
	cfg := testConfig()
	cfg.Defaults.Dispatch.MaxConcurrent = &one
	d, rt, id := startRunning(t, cfg, "claude")
	_ = d.Report(id, hook(t, "Stop", "a"))
	// Another run takes the only slot, so the next follow-up queues.
	other, err := d.Start(context.Background(), cfg, Request{Template: "claude", Prompt: "y", Cwd: t.TempDir(), Mode: ModeInteractive})
	if err != nil || other.Queued {
		t.Fatalf("other = %+v, %v", other, err)
	}
	queued, err := d.Send(context.Background(), id, "later")
	if err != nil || !queued.Queued {
		t.Fatalf("follow-up = %+v, %v; want it queued", queued, err)
	}
	_, err = d.Send(context.Background(), id, "again")
	if err == nil || !strings.Contains(err.Error(), "is already queued for a concurrency slot") {
		t.Fatalf("second follow-up error = %v", err)
	}
	if len(rt.steers()) != 0 {
		t.Fatalf("a queued follow-up steered: %v", rt.steers())
	}
}
