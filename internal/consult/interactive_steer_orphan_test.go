package consult

import (
	"context"
	"strings"
	"testing"
)

// gatedSteerRuntime is a bridged runtime whose mod acks the steer only once
// the test lets it, so reports can land between arming and the ack.
type gatedSteerRuntime struct {
	*bridgedSteerRuntime
	armed, release chan struct{}
}

func (r *gatedSteerRuntime) Steer(ctx context.Context, pane, text string, arm func() error) (bool, error) {
	if err := arm(); err != nil {
		return false, err
	}
	r.smu.Lock()
	r.commands = append(r.commands, commandIDFrom(ctx))
	r.smu.Unlock()
	close(r.armed)
	<-r.release
	return true, nil
}

// startGatedSteer starts a bridged dispatch running turn #1 and sends a steer
// that is armed but not yet acked; ack lets the ack through and returns the
// send's result.
func startGatedSteer(t *testing.T) (d *Dispatcher, id, cmd string, ack func() SendResult) {
	t.Helper()
	d, base, id := startBridgedRunning(t)
	rt := &gatedSteerRuntime{bridgedSteerRuntime: base, armed: make(chan struct{}), release: make(chan struct{})}
	d.SetInteractiveRuntime(rt)
	done := make(chan SendResult, 1)
	go func() {
		res, err := d.Send(context.Background(), id, "also say BANANA")
		if err != nil {
			t.Errorf("steer: %v", err)
		}
		done <- res
	}()
	<-rt.armed
	return d, id, rt.lastSteerCommand(), func() SendResult { close(rt.release); return <-done }
}

// An ack that lands after the turn it steered completed without folding it
// leaves no steer riding a closed turn: it resolves lost, may have run, and
// the run takes sends again.
func TestSteerAckAfterItsTurnClosedIsLost(t *testing.T) {
	d, id, _, ack := startGatedSteer(t)
	reportAll(t, d, id, bridgeStop(t, "e-stop", "t1", "essay"))
	res := ack()
	rec, _ := d.Get(id)
	steer := turnByID(rec, res.TurnID)
	if steer.Outcome != TurnLost || !strings.Contains(steer.Text, "may not have run") {
		t.Fatalf("steer = %+v, want lost with a may-have-run notice", steer)
	}
	if rec.Status != StatusIdle {
		t.Fatalf("status = %s, want idle", rec.Status)
	}
	if _, err := d.Send(context.Background(), id, "next"); err != nil {
		t.Fatalf("follow-up after the orphaned steer: %v", err)
	}
}

// A turn.complete that names a steer as folded before its ack arrived
// resolves it with the turn's result at once; the late ack changes nothing.
func TestSteerFoldListedBeforeAckFolds(t *testing.T) {
	d, id, cmd, ack := startGatedSteer(t)
	reportAll(t, d, id, bridgeFoldedStop(t, "e-stop", "t1", "BANANA\nDONE", cmd))
	res := ack()
	rec, _ := d.Get(id)
	got := wantTurn(t, rec, res.TurnID, TurnFinished, "BANANA\nDONE")
	if got.SteerFate != steerFolded || rec.Status != StatusIdle {
		t.Fatalf("steer fate %q, status %s; want folded, idle", got.SteerFate, rec.Status)
	}
}

// A turn that closes by a path other than a Stop (here its last background
// task stopped while it waited) resolves the steer folded into it with its
// result.
func TestSteerFoldedResolvesWhenItsTurnClosesWithoutAStop(t *testing.T) {
	fx := loadSteerFixture(t, "folded")
	r := startSteerRun(t)
	var hooks []map[string]any
	for _, h := range fx.hooks {
		if h["event"] == "Stop" {
			h["background_tasks"] = []any{map[string]any{"id": "b1", "type": "shell", "status": "running"}}
		}
		hooks = append(hooks, h)
	}
	path := writeSteerTranscript(t, fx.transcript)
	r.play(t, hooks[:1], path)
	if err := r.d.Report(r.id, bashStarted(t, "bg-start", "prompt-1", "tu-1", "b1", "sleep 500")); err != nil {
		t.Fatal(err)
	}
	r.play(t, hooks[1:], path)
	if rec := r.record(t); rec.Status != StatusWaiting {
		t.Fatalf("status = %s, want #1 waiting on b1", rec.Status)
	}
	if err := r.d.Report(r.id, taskStopped(t, "bg-stop", "prompt-1", "tu-2", "b1")); err != nil {
		t.Fatal(err)
	}
	rec := r.record(t)
	n := turnByID(rec, r.id+"#1")
	if n.Outcome != TurnFinished || rec.Status != StatusIdle {
		t.Fatalf("turn #1 = %+v, status %s; want it finished by its task stopping", n, rec.Status)
	}
	wantTurn(t, rec, r.steerID, TurnFinished, n.Text)
}
