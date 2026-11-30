package consult

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// screenRuntime is a fake runtime whose pane shows a settable screen.
type screenRuntime struct {
	*fakeInteractiveRuntime
	mu     sync.Mutex
	screen string
}

func (r *screenRuntime) PaneSnapshot(string) (string, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.screen, false, nil
}

func (r *screenRuntime) show(screen string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.screen = screen
}

func agyScreen(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../tmux/testdata/antigravity_" + name + ".txt")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func turnOf(t *testing.T, d *Dispatcher, id, turnID string) Turn {
	t.Helper()
	rec, err := d.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	for _, turn := range rec.Turns {
		if turn.TurnID == turnID {
			return turn
		}
	}
	t.Fatalf("no turn %s in %+v", turnID, rec.Turns)
	return Turn{}
}

// agy fires no Stop for an Escape in its TUI, so an interrupted dispatch
// turn would stay open and hold its slot. The sweep reads the interruption
// off the pane and closes the turn; a Stop agy might send late for it must
// not close the next turn.
func TestAgyEscapeInThePaneClosesTheTurnAsInterrupted(t *testing.T) {
	now := time.Date(2026, time.November, 29, 1, 0, 0, 0, time.UTC)
	d := NewDispatcher(newFakeRecorder())
	d.now = sharedClock(&now)
	rt := &screenRuntime{fakeInteractiveRuntime: &fakeInteractiveRuntime{arm: true, empty: true}, screen: agyScreen(t, "busy")}
	d.SetInteractiveRuntime(rt)
	started, err := d.Start(context.Background(), testConfig(), Request{Template: "antigravity", Prompt: "hello", Cwd: t.TempDir(), Mode: ModeInteractive, Kind: "dispatch", ReleaseOnFinish: boolPtr(false)})
	if err != nil {
		t.Fatal(err)
	}
	waitForArmed(t, d, started.ID)
	if err := d.Report(started.ID, claudeHook(t, "submit-1", "UserPromptSubmit", dispatchPreamble+" hello")); err != nil {
		t.Fatal(err)
	}
	first := started.ID + "#1"

	d.Sweep(time.Time{})
	if got := turnOf(t, d, started.ID, first); got.Outcome != "" {
		t.Fatalf("a busy pane closed the turn: %+v", got)
	}

	rt.show(agyScreen(t, "after_escape"))
	d.Sweep(time.Time{})
	got := turnOf(t, d, started.ID, first)
	if got.Outcome != TurnInterrupted || !strings.Contains(got.Text, "Escape") {
		t.Fatalf("turn after Escape = %+v, want interrupted", got)
	}
	if n := d.slots.InUse(); n != 0 {
		t.Fatalf("slots in use = %d after the interrupted turn closed", n)
	}

	sent, err := d.Send(context.Background(), started.ID, "next")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Report(started.ID, claudeStop(t, "late-stop", "stale reply", map[string]any{"session_id": ""})); err != nil {
		t.Fatal(err)
	}
	if got := turnOf(t, d, started.ID, sent.TurnID); got.Outcome != "" {
		t.Fatalf("a late Stop for the interrupted turn closed the follow-up: %+v", got)
	}
	rt.show(agyScreen(t, "busy"))
	if err := d.Report(started.ID, claudeHook(t, "submit-2", "UserPromptSubmit", "next")); err != nil {
		t.Fatal(err)
	}
	if err := d.Report(started.ID, claudeStop(t, "stop-2", "fresh reply", map[string]any{"session_id": ""})); err != nil {
		t.Fatal(err)
	}
	if got := turnOf(t, d, started.ID, sent.TurnID); got.Outcome != TurnFinished || got.Text != "fresh reply" {
		t.Fatalf("follow-up = %+v, want finished with its own reply", got)
	}
}
