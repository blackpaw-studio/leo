package consult

import (
	"context"
	"strings"
	"testing"
	"time"
)

// notifyingSteerRun plays fixture name on a run whose caller is notified,
// then sweeps the notifications it owes.
func notifyingSteerRun(t *testing.T, name string) (*steerRun, *fakeNotificationDelivery) {
	t.Helper()
	delivery := &fakeNotificationDelivery{ready: true}
	fx := loadSteerFixture(t, name)
	r := startSteerRun(t, func(d *Dispatcher, req *Request) {
		d.SetNotificationDelivery(delivery)
		req.Kind, req.CallerPaneID, req.CallerHarness, req.CallerSessionID, req.ReleaseOnFinish = "dispatch", "%9", "claude", "$1", boolPtr(false)
	})
	r.play(t, fx.hooks, writeSteerTranscript(t, fx.transcript))
	r.d.SweepNotifications(context.Background())
	return r, delivery
}

// A steer folded into turn N resolves with N's Stop: the caller gets one
// notification, N's, naming the steer it covered. Waiting on the steer's
// own id still returns its result.
func TestSteerFoldedCoalescesNotification(t *testing.T) {
	r, delivery := notifyingSteerRun(t, "folded")
	if len(delivery.calls) != 1 {
		t.Fatalf("notifications = %q, want one", delivery.calls)
	}
	call := delivery.calls[0]
	if !strings.Contains(call, r.id+"#1") || !strings.Contains(call, "covers steer "+r.steerID) {
		t.Fatalf("notification = %q, want turn #1's naming steer %s", call, r.steerID)
	}
	rec := r.record(t)
	if n := rec.Notifications[r.steerID]; n.Disposition != NotificationSuppressed {
		t.Fatalf("steer notice = %+v, want it suppressed, covered by #1's", n)
	}
	entries := r.d.Wait(context.Background(), []string{r.steerID}, time.Second)
	if len(entries) != 1 || entries[0].Outcome != TurnFinished || entries[0].Text != "BANANA\nDONE" {
		t.Fatalf("wait on the steer = %+v, want its folded result", entries)
	}
}

// A drained steer runs as a turn of its own and notifies on its own; the
// turn it steered names no steer.
func TestSteerDrainedNotifiesOnItsOwn(t *testing.T) {
	r, delivery := notifyingSteerRun(t, "drained")
	if len(delivery.calls) != 2 {
		t.Fatalf("notifications = %d, want one per turn", len(delivery.calls))
	}
	for _, call := range delivery.calls {
		if strings.Contains(call, "covers steer") {
			t.Fatalf("notification %q names a steer it did not cover", call)
		}
	}
	joined := strings.Join(delivery.calls, "\n")
	if !strings.Contains(joined, "dispatch "+r.steerID+" ") || !strings.Contains(joined, "dispatch "+r.id+"#1 ") {
		t.Fatalf("notifications = %q, want the steer's own and turn #1's", delivery.calls)
	}
}

// A Stop that only pauses turn N on background work does not resolve the
// steer folded into it with N's interim text: the steer waits with N and
// resolves with N's final result, and the caller still gets one
// notification, N's final one, naming the steer.
func TestSteerFoldedWaitsWithItsTurn(t *testing.T) {
	delivery := &fakeNotificationDelivery{ready: true}
	fx := loadSteerFixture(t, "folded")
	r := startSteerRun(t, func(d *Dispatcher, req *Request) {
		d.SetNotificationDelivery(delivery)
		req.Kind, req.CallerPaneID, req.CallerHarness, req.CallerSessionID, req.ReleaseOnFinish = "dispatch", "%9", "claude", "$1", boolPtr(false)
	})
	path := writeSteerTranscript(t, fx.transcript)
	var stop map[string]any
	for _, h := range fx.hooks {
		if h["event"] == "Stop" {
			h["background_tasks"] = []any{map[string]any{"id": "b1", "type": "shell", "status": "running"}}
			stop = h
		}
	}
	r.play(t, fx.hooks, path)
	rec := r.record(t)
	if steer := turnByID(rec, r.steerID); steer.Outcome != "" || rec.Status != StatusWaiting || turnByID(rec, r.id+"#1").Outcome != "" {
		t.Fatalf("after the pausing Stop: steer %+v, status %s; want the steer open while #1 waits", steer, rec.Status)
	}
	r.d.SweepNotifications(context.Background())
	if len(delivery.calls) != 0 {
		t.Fatalf("notifications = %q while #1 waits, want none", delivery.calls)
	}

	final := map[string]any{"event": "Stop", "ms": 99999, "session_id": stop["session_id"], "prompt_id": stop["prompt_id"], "last_assistant_message": "FINAL", "background_tasks": []any{}}
	r.play(t, []map[string]any{final}, path)
	rec = r.record(t)
	n := wantTurn(t, rec, r.id+"#1", TurnFinished, turnByID(rec, r.id+"#1").Text)
	if !strings.Contains(n.Text, "FINAL") {
		t.Fatalf("turn #1 text = %q, want its final result", n.Text)
	}
	wantTurn(t, rec, r.steerID, TurnFinished, n.Text)
	r.d.SweepNotifications(context.Background())
	if len(delivery.calls) != 1 || !strings.Contains(delivery.calls[0], "covers steer "+r.steerID) {
		t.Fatalf("notifications = %q, want one, #1's final one naming the steer", delivery.calls)
	}
}

// Releasing a run whose turn waits on background work with a steer folded
// into it resolves the steer with that turn's result, not as unrun.
func TestReleaseResolvesFoldedSteerWithItsTurn(t *testing.T) {
	fx := loadSteerFixture(t, "folded")
	r := startSteerRun(t)
	for _, h := range fx.hooks {
		if h["event"] == "Stop" {
			h["background_tasks"] = []any{map[string]any{"id": "b1", "type": "shell", "status": "running"}}
		}
	}
	r.play(t, fx.hooks, writeSteerTranscript(t, fx.transcript))
	if _, err := r.d.Release(r.id); err != nil {
		t.Fatal(err)
	}
	rec := r.record(t)
	n := wantTurn(t, rec, r.id+"#1", TurnFinished, "BANANA\nDONE")
	wantTurn(t, rec, r.steerID, n.Outcome, n.Text)
}
