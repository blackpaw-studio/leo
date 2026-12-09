package consult

import (
	"strings"
	"testing"
	"time"
)

// steerTurn is a steer the previous daemon sent into d-adopt#1.
func steerTurn(delivered bool) Turn {
	return Turn{TurnID: "d-adopt#2", Source: TurnSourceOrchestrator, StartedAt: adoptNow.Add(-5 * time.Second), Text: "also say BANANA", Steer: true, SteeredInto: "d-adopt#1", Delivered: delivered}
}

// An unseen steer is no sent turn the dead daemon left in flight: it does
// not refuse the whole run's adoption.
func TestAdoptRefusalSkipsSteers(t *testing.T) {
	for _, delivered := range []bool{false, true} {
		rec := workingRecord()
		rec.Turns = append(rec.Turns, steerTurn(delivered))
		if got := adoptRefusal(rec, ownedProbe("tok"), nil); got != "" {
			t.Fatalf("delivered=%v: adoptRefusal = %q, want adoptable", delivered, got)
		}
	}
}

// Adoption keeps the run, and resolves its unseen or riding steer lost:
// the command id or arming that would have placed it lived only in the dead
// daemon, so it may or may not have run. A steer the session already runs
// as its own turn is kept like any working turn.
func TestAdoptionResolvesOpenSteersLost(t *testing.T) {
	for _, tc := range []struct {
		name string
		turn Turn
	}{
		{"unseen", steerTurn(false)},
		{"riding", steerTurn(true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &adoptingRuntime{fakeInteractiveRuntime: &fakeInteractiveRuntime{alive: true}, probe: ownedProbe("")}
			rec := workingRecord()
			rec.Turns = append(rec.Turns, tc.turn)
			d, _ := restartWith(t, rec, rt)
			got := mustGet(t, d, "d-adopt")
			if got.Status != StatusRunning || got.Turns[0].Outcome != "" {
				t.Fatalf("status %s, turn #1 %+v; want the run adopted with #1 running", got.Status, got.Turns[0])
			}
			steer := got.Turns[1]
			if steer.Outcome != TurnLost || !strings.Contains(steer.Text, "may not have run") || !strings.Contains(steer.Text, "also say BANANA") {
				t.Fatalf("steer = %+v, want lost with a may-not-have-run notice", steer)
			}
			if d.runs["d-adopt"].pendingSteer != "" {
				t.Fatal("an adopted run still holds a pending steer")
			}
		})
	}
	rt := &adoptingRuntime{fakeInteractiveRuntime: &fakeInteractiveRuntime{alive: true}, probe: ownedProbe("")}
	rec := workingRecord()
	drained := steerTurn(true)
	drained.SteerFate = steerDrained
	rec.Turns = append(rec.Turns, drained)
	d, _ := restartWith(t, rec, rt)
	if got := mustGet(t, d, "d-adopt"); got.Turns[1].Outcome != "" {
		t.Fatalf("drained steer = %+v, want it kept running", got.Turns[1])
	}
}
