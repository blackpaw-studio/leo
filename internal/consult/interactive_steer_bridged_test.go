package consult

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/blackpaw-studio/leo/internal/bridge"
)

// bridgedSteerRuntime is a bridged fake runtime that steers the way a live
// bridge does: the mod acks the steer, under the command id the dispatcher
// picked, which it records.
type bridgedSteerRuntime struct {
	*bridgedFakeRuntime
	smu      sync.Mutex
	commands []string
}

func (r *bridgedSteerRuntime) Steer(ctx context.Context, _ string, _ string, arm func() error) (bool, error) {
	if err := arm(); err != nil {
		return false, err
	}
	r.smu.Lock()
	defer r.smu.Unlock()
	r.commands = append(r.commands, commandIDFrom(ctx))
	return true, nil
}

func (r *bridgedSteerRuntime) lastSteerCommand() string {
	r.smu.Lock()
	defer r.smu.Unlock()
	return r.commands[len(r.commands)-1]
}

// startBridgedRunning starts a bridged claude dispatch whose opening turn
// (bridge turn t1) is running.
func startBridgedRunning(t *testing.T) (*Dispatcher, *bridgedSteerRuntime, string) {
	t.Helper()
	d := NewDispatcher(newFakeRecorder())
	rt := &bridgedSteerRuntime{bridgedFakeRuntime: &bridgedFakeRuntime{fakeInteractiveRuntime: &fakeInteractiveRuntime{arm: true, empty: true}, bridges: true}}
	d.SetInteractiveRuntime(rt)
	started, err := d.Start(context.Background(), testConfig(), Request{Template: "claude", Prompt: "hello", Cwd: t.TempDir(), Mode: ModeInteractive})
	if err != nil {
		t.Fatal(err)
	}
	waitForArmed(t, d, started.ID)
	open := bridge.OpeningID(DispatchBridgeKey(started.ID), requestPrompt(Request{Prompt: "hello"}))
	reportAll(t, d, started.ID, bridgeStart(t, "bridge:turn.start:t1", "t1", "hello", open))
	if rec, _ := d.Get(started.ID); rec.Status != StatusRunning {
		t.Fatalf("setup: status = %s, want running", rec.Status)
	}
	return d, rt, started.ID
}

// steerBridged steers the running dispatch and returns the steer's turn id
// and the command id it travelled under.
func steerBridged(t *testing.T, d *Dispatcher, rt *bridgedSteerRuntime, id, text string) (string, string) {
	t.Helper()
	res, err := d.Send(context.Background(), id, text)
	if err != nil || !res.Delivered || res.SteeredInto != id+"#1" {
		t.Fatalf("steer = %+v, %v; want delivered into #1", res, err)
	}
	return res.TurnID, rt.lastSteerCommand()
}

func bridgeReport(t *testing.T, eventID string, fields map[string]any) HookReport {
	t.Helper()
	b, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return HookReport{EventID: eventID, Payload: b}
}

func bridgeFoldedStop(t *testing.T, eventID, turnID, message string, folded ...string) HookReport {
	return bridgeReport(t, eventID, map[string]any{"hook_event_name": "Stop", "bridge_turn_id": turnID, "last_assistant_message": message, "folded_command_ids": folded})
}

func TestSteerBridgedFoldedResolvesWithTurnN(t *testing.T) {
	d, rt, id := startBridgedRunning(t)
	steer, cmd := steerBridged(t, d, rt, id, "also say BANANA")
	reportAll(t, d, id, bridgeFoldedStop(t, "e-stop", "t1", "BANANA\nDONE", cmd))
	rec, _ := d.Get(id)
	got := wantTurn(t, rec, steer, TurnFinished, "BANANA\nDONE")
	wantTurn(t, rec, id+"#1", TurnFinished, "BANANA\nDONE")
	if got.SteerFate != steerFolded || rec.Status != StatusIdle || rec.Steered {
		t.Fatalf("steer fate %q, status %s, steered %v; want folded, idle, not steered", got.SteerFate, rec.Status, rec.Steered)
	}
}

func TestSteerBridgedDrainedClaimedByCommandID(t *testing.T) {
	d, rt, id := startBridgedRunning(t)
	steer, cmd := steerBridged(t, d, rt, id, "end with KUMQUAT")
	reportAll(t, d, id, bridgeStop(t, "e-stop1", "t1", "essay"))
	rec, _ := d.Get(id)
	wantTurn(t, rec, id+"#1", TurnFinished, "essay")
	if got := turnByID(rec, steer); got.Outcome != "" || got.SteerFate != steerDrained || rec.Status != StatusRunning {
		t.Fatalf("after turn #1: steer %+v, status %s; want it drained and running next", got, rec.Status)
	}
	if got := d.slots.InUse(); got != 1 || !turnByID(rec, steer).SlotHeld {
		t.Fatalf("slots in use = %d; want the drained steer holding #1's slot", got)
	}
	reportAll(t, d, id, bridgeStart(t, "e-start2", "t2", "end with KUMQUAT", cmd), bridgeStop(t, "e-stop2", "t2", "essay KUMQUAT"))
	rec, _ = d.Get(id)
	wantTurn(t, rec, steer, TurnFinished, "essay KUMQUAT")
	if rec.Status != StatusIdle || rec.Steered || len(rec.Turns) != 2 {
		t.Fatalf("status %s, steered %v, %d turns; want idle, not steered, no turn opened", rec.Status, rec.Steered, len(rec.Turns))
	}
	if got := d.slots.InUse(); got != 0 {
		t.Fatalf("slots in use = %d after the drained steer ended, want 0", got)
	}
}

func TestSteerBridgedDropInterrupted(t *testing.T) {
	d, rt, id := startBridgedRunning(t)
	steer, cmd := steerBridged(t, d, rt, id, "go left")
	reportAll(t, d, id, bridgeReport(t, "bridge:steer.drop:"+cmd, map[string]any{"hook_event_name": "steerdrop", "command_id": cmd, "message": "the prompt was removed from the queue before it ran"}))
	rec, _ := d.Get(id)
	got := turnByID(rec, steer)
	if got.Outcome != TurnInterrupted || got.Text != "the prompt was removed from the queue before it ran" {
		t.Fatalf("steer = %+v, want interrupted with the drop reason", got)
	}
	if turnByID(rec, id+"#1").Outcome != "" || rec.Status != StatusRunning {
		t.Fatalf("status %s; want turn #1 still running", rec.Status)
	}
}

func TestSteerBridgedAbortedTurnInterruptsSteer(t *testing.T) {
	d, rt, id := startBridgedRunning(t)
	steer, cmd := steerBridged(t, d, rt, id, "go left")
	reportAll(t, d, id, bridgeReport(t, "e-abort", map[string]any{"hook_event_name": "Interrupt", "bridge_turn_id": "t1"}))
	rec, _ := d.Get(id)
	if got := turnByID(rec, steer); got.Outcome != TurnInterrupted {
		t.Fatalf("steer = %+v, want interrupted with the turn it steered", got)
	}
	if got := turnByID(rec, id+"#1"); got.Outcome != TurnInterrupted {
		t.Fatalf("turn #1 = %+v, want interrupted", got)
	}
	// The mod's late drop for it changes nothing.
	before := turnByID(rec, steer)
	reportAll(t, d, id, bridgeReport(t, "bridge:steer.drop:"+cmd, map[string]any{"hook_event_name": "steerdrop", "command_id": cmd, "message": "dropped"}))
	rec, _ = d.Get(id)
	if after := turnByID(rec, steer); after.Text != before.Text || after.Outcome != before.Outcome {
		t.Fatalf("late drop changed the steer: %+v -> %+v", before, after)
	}
}

// A steer the bridge carried without its stamp (a paste reaching the mod as
// composer input) is still leo's: the turn it starts is claimed by its text
// and the run does not read steered.
func TestSteerBridgedTmuxFallbackNotSteered(t *testing.T) {
	d, rt, id := startBridgedRunning(t)
	steer, _ := steerBridged(t, d, rt, id, "end with KUMQUAT")
	reportAll(t, d, id,
		bridgeStop(t, "e-stop1", "t1", "essay"),
		bridgeReport(t, "e-start2", map[string]any{"hook_event_name": "UserPromptSubmit", "bridge_turn_id": "t2", "prompt": "end with KUMQUAT", "origin": "composer"}),
		bridgeStop(t, "e-stop2", "t2", "essay KUMQUAT"))
	rec, _ := d.Get(id)
	wantTurn(t, rec, steer, TurnFinished, "essay KUMQUAT")
	if rec.Steered || len(rec.Turns) != 2 {
		t.Fatalf("steered %v, %d turns; want leo's steer claimed, not a person's turn", rec.Steered, len(rec.Turns))
	}
}
