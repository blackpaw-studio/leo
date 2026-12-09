package consult

import (
	"context"
	"strings"
	"testing"
	"time"
)

// wantEndedSteerNotice checks turn is a steer that resolved with outcome and
// the notice that it may not have run, quoting how it began.
func wantEndedSteerNotice(t *testing.T, turn Turn, outcome TurnOutcome, began string) {
	t.Helper()
	if !turn.Steer || turn.Outcome != outcome {
		t.Fatalf("steer turn = %+v, want outcome %s", turn, outcome)
	}
	if !strings.Contains(turn.Text, "before this steer was seen to run: it may not have run") || !strings.Contains(turn.Text, began) {
		t.Fatalf("steer text = %q, want a may-not-have-run notice quoting %q", turn.Text, began)
	}
}

// A run that ends on its own while a steer is unseen resolves the steer lost,
// with a notice, after the turn it steered finished as usual.
func TestSteerUndeliveredOnStopResolves(t *testing.T) {
	now := time.Date(2026, time.December, 8, 12, 0, 0, 0, time.UTC)
	d, rt, id := startRunning(t, testConfig(), "claude")
	d.now = sharedClock(&now)
	res, err := d.Send(context.Background(), id, "also say BANANA")
	if err != nil {
		t.Fatal(err)
	}
	_ = d.Report(id, hook(t, "Stop", "a"))
	rt.setAlive(false)
	d.Sweep(now)
	now = now.Add(finalReportGrace)
	d.Sweep(now)

	rec, _ := d.Get(id)
	if rec.Status != StatusClosed {
		t.Fatalf("status = %s, want closed", rec.Status)
	}
	wantEndedSteerNotice(t, turnByID(rec, res.TurnID), TurnLost, "also say BANANA")
	if got := turnByID(rec, id+"#1"); got.Outcome != TurnFinished {
		t.Fatalf("steered turn = %+v, want it finished as usual", got)
	}
}

func TestSteerOnCancelInterrupted(t *testing.T) {
	d, _, id := startRunning(t, testConfig(), "claude")
	res, err := d.Send(context.Background(), id, "also say BANANA")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Cancel(id); err != nil {
		t.Fatal(err)
	}
	rec, _ := d.Get(id)
	wantEndedSteerNotice(t, turnByID(rec, res.TurnID), TurnInterrupted, "also say BANANA")
	if d.runs[id].pendingSteer != "" {
		t.Fatalf("pendingSteer = %q after the run ended", d.runs[id].pendingSteer)
	}
}

// A run released while waiting on background work resolves an unseen steer
// released, saying why.
func TestSteerOnReleaseReleased(t *testing.T) {
	now := time.Date(2026, time.December, 8, 12, 0, 0, 0, time.UTC)
	d, _, _, id := startNotifyingWaiting(t, &now, "the loop is running")
	d.mu.Lock()
	s := d.runs[id]
	steer := d.openSteerLocked(s, "also say BANANA", id+"#1").TurnID
	d.mu.Unlock()

	rec, err := d.Release(id)
	if err != nil {
		t.Fatal(err)
	}
	turn := turnByID(rec, steer)
	if turn.Outcome != TurnReleased || !strings.Contains(turn.Text, "released") || !strings.Contains(turn.Text, "before this steer was seen to run") || !strings.Contains(turn.Text, "also say BANANA") {
		t.Fatalf("steer turn = %+v, want released with a reason quoting the steer", turn)
	}
	if d.runs[id].pendingSteer != "" {
		t.Fatalf("pendingSteer = %q after release", d.runs[id].pendingSteer)
	}
	if n := rec.Notifications[steer]; n.Disposition != NotificationSuppressed {
		t.Fatalf("steer notice = %+v, want it suppressed like any released turn", n)
	}
}

// A steer being handed to the pane when the daemon shuts down may or may not
// have landed: it resolves lost, saying so, not as a plain rejection.
func TestSteerOnShutdownLost(t *testing.T) {
	ctx, shutdown := context.WithCancel(context.Background())
	d := NewDispatcherWithOnStart(newFakeRecorder(), ctx, nil)
	d, rt, id := startRunningOn(t, d, testConfig(), "claude")
	rt.steerErr = context.Canceled
	rt.beforeSteer = shutdown
	res, err := d.Send(context.Background(), id, "also say BANANA")
	if err == nil {
		t.Fatal("steer across shutdown returned no error")
	}
	rec, _ := d.Get(id)
	turn := turnByID(rec, res.TurnID)
	if turn.Outcome != TurnLost || !strings.Contains(turn.Text, "shut down") || !strings.Contains(turn.Text, "may not have run") {
		t.Fatalf("steer turn = %+v, want lost with a shutdown notice", turn)
	}
}
