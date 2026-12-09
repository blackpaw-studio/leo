package consult

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/bridge"
	"github.com/blackpaw-studio/leo/internal/tmux"
)

const (
	steerBusyEmptyScreen = "⏺ Starting.\n\n✳ Sprouting… (6s · ↓ 80 tokens)\n\n" + steerRule + "\n❯ \n" + steerRule + "\n  ⏵⏵ auto mode on (shift+tab to cycle) · esc to interrupt\n"
	steerBusyDraftScreen = "⏺ Starting.\n\n✢ Creating… (7s · ↓ 80 tokens)\n\n" + steerRule + "\n❯ half typed draft\n" + steerRule + "\n  ⏵⏵ auto mode on (shift+tab to cycle)\n"
	steerIdleScreen      = "⏺ Done.\n\n" + steerRule + "\n❯ \n" + steerRule + "\n"
	steerRule            = "────────────────────────────────────────────────────────────"
)

// steerPaneRuntime is a TmuxInteractiveRuntime whose tmux shows before
// until a paste, then before with text typed into its composer. It
// records every argv.
func steerPaneRuntime(t *testing.T, before, text string) (*TmuxInteractiveRuntime, func() [][]string) {
	t.Helper()
	r := NewInteractiveRuntime("x", nil, nil, "tmux", "/opt/leo")
	var mu sync.Mutex
	var calls [][]string
	pasted := false
	r.ExecCommandContext = func(_ context.Context, _ string, args ...string) *exec.Cmd {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, append([]string(nil), args...))
		switch {
		case slices.Contains(args, "paste-buffer"):
			pasted = true
		case slices.Contains(args, "capture-pane"):
			screen := before
			if pasted {
				screen = strings.Replace(before, "❯ \n", "❯ "+text+"\n", 1)
			}
			return exec.Command("printf", "%s", screen)
		case slices.Contains(args, "display-message"):
			return exec.Command("printf", "%%1\t/dev/ttys009\tcaller:2\n")
		}
		return exec.Command("true")
	}
	return r, func() [][]string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}
}

func verbs(calls [][]string) []string {
	var out []string
	for _, c := range calls {
		for _, v := range []string{"capture-pane", "load-buffer", "paste-buffer", "send-keys", "display-message", "delete-buffer"} {
			if slices.Contains(c, v) {
				out = append(out, v)
			}
		}
	}
	return out
}

// An unbridged steer pastes into a running claude whose composer is empty
// and submits it; the session's submit, not the runtime, acks it.
func TestSteerUnbridgedPastesIntoBusyEmpty(t *testing.T) {
	const text = "also say BANANA before DONE"
	r, calls := steerPaneRuntime(t, steerBusyEmptyScreen, text)
	armed := false
	acked, err := r.Steer(context.Background(), "%1", text, func() error { armed = true; return nil })
	if err != nil {
		t.Fatalf("Steer = %v", err)
	}
	got := verbs(calls())
	if acked || !armed || got[0] != "capture-pane" || !slices.Contains(got, "paste-buffer") || got[len(got)-1] != "send-keys" {
		t.Fatalf("acked %v, armed %v, tmux %v; want a pasted, armed, unacked steer ending in Enter", acked, armed, got)
	}
}

// A draft in a running claude's composer refuses a pasted steer, as a
// transient error, and nothing is pasted over it.
func TestSteerUnbridgedDraftTransient(t *testing.T) {
	r, calls := steerPaneRuntime(t, steerBusyDraftScreen, "x")
	_, err := r.Steer(context.Background(), "%1", "go left", func() error { return nil })
	if err == nil || !strings.Contains(err.Error(), "composer holds a draft; wait and retry") {
		t.Fatalf("Steer = %v, want a transient draft refusal", err)
	}
	if slices.Contains(verbs(calls()), "paste-buffer") {
		t.Fatal("a steer was pasted over a draft")
	}
}

// An ordinary follow-up still refuses a running claude, empty composer or
// not: only a steer may paste mid-turn.
func TestFollowUpStillRefusesBusyEmpty(t *testing.T) {
	r, calls := steerPaneRuntime(t, steerBusyEmptyScreen, "x")
	err := r.Inject(context.Background(), "%1", "next", func() error { return nil })
	if !errors.Is(err, tmux.ErrComposerBusy) {
		t.Fatalf("Inject = %v, want ErrComposerBusy", err)
	}
	if slices.Contains(verbs(calls()), "paste-buffer") {
		t.Fatal("a follow-up was pasted into a running turn")
	}
}

// Over a live bridge a steer is the mod's steer command, sent under the
// dispatcher's command id and acked by the mod; tmux is never touched.
func TestSteerOverBridgeSendsSteerCommand(t *testing.T) {
	g := newBridgeRig(t, "2.1.340")
	g.launch(t, "d-steer", "claude", "brief")
	stream := g.connectAndAckOpening(t, "dispatch.d-steer")
	before := g.callCount("capture-pane")
	type res struct {
		acked bool
		err   error
	}
	done := make(chan res, 1)
	armed := false
	go func() {
		acked, err := g.r.Steer(withCommandID(context.Background(), "cmd-steer"), rigPane, "go left", func() error { armed = true; return nil })
		done <- res{acked, err}
	}()
	cmd := nextCommand(t, stream)
	if cmd.Op != bridge.OpSteer || cmd.Text != "go left" || cmd.ID != "cmd-steer" {
		t.Fatalf("command = %+v, want a steer under the dispatcher's id", cmd)
	}
	if err := g.apply(t, "dispatch.d-steer", bridge.Report{Type: bridge.ReportAck, ID: cmd.ID, OK: true}); err != nil {
		t.Fatal(err)
	}
	got := <-done
	if got.err != nil || !got.acked || !armed {
		t.Fatalf("Steer = %+v (armed %v), want acked", got, armed)
	}
	if n := g.callCount("capture-pane"); n != before {
		t.Fatal("a bridged steer touched the composer")
	}
}

// A steer the mod never acks is withdrawn and reported unacked, never
// left queued for a later run of it.
func TestSteerOverBridgeAckTimeoutUnacked(t *testing.T) {
	g := newBridgeRig(t, "2.1.340")
	g.r.SetBridge(InteractiveBridge{Hub: g.hub, Launcher: g.r.bridge.Launcher, ConnectTimeout: time.Second, SendTimeout: 30 * time.Millisecond})
	g.launch(t, "d-unacked", "claude", "brief")
	g.connectAndAckOpening(t, "dispatch.d-unacked")
	_, err := g.r.Steer(context.Background(), rigPane, "go left", func() error { return nil })
	if !errors.Is(err, errSteerUnacked) {
		t.Fatalf("Steer = %v, want errSteerUnacked", err)
	}
	if st := g.hub.State("dispatch.d-unacked"); st.Pending != 0 {
		t.Fatalf("pending = %d, want the steer withdrawn", st.Pending)
	}
}

// A steer the hub wrote to the mod's stream but the mod never acked may
// still run: it is not reported withdrawn and safe to retry.
func TestSteerOverBridgeWrittenButUnackedMayHaveRun(t *testing.T) {
	g := newBridgeRig(t, "2.1.340")
	g.r.SetBridge(InteractiveBridge{Hub: g.hub, Launcher: g.r.bridge.Launcher, ConnectTimeout: time.Second, SendTimeout: 200 * time.Millisecond})
	g.launch(t, "d-written", "claude", "brief")
	stream := g.connectAndAckOpening(t, "dispatch.d-written")
	done := make(chan error, 1)
	go func() {
		_, err := g.r.Steer(context.Background(), rigPane, "go left", func() error { return nil })
		done <- err
	}()
	if cmd := nextCommand(t, stream); cmd.Op != bridge.OpSteer {
		t.Fatalf("command = %+v, want the steer", cmd)
	}
	if err := <-done; !errors.Is(err, errSteerMayHaveRun) || errors.Is(err, errSteerUnacked) {
		t.Fatalf("Steer = %v, want errSteerMayHaveRun", err)
	}
}

func TestSteerOverBridgeUnsupportedRejected(t *testing.T) {
	g := newBridgeRig(t, "2.1.340")
	g.launch(t, "d-old", "claude", "brief")
	stream := g.connectAndAckOpening(t, "dispatch.d-old")
	done := make(chan error, 1)
	go func() {
		_, err := g.r.Steer(context.Background(), rigPane, "go left", func() error { return nil })
		done <- err
	}()
	cmd := nextCommand(t, stream)
	_ = g.apply(t, "dispatch.d-old", bridge.Report{Type: bridge.ReportAck, ID: cmd.ID, OK: false, Error: "unsupported: wait:false rejected"})
	if err := <-done; !errors.Is(err, ErrSteerUnsupported) {
		t.Fatalf("Steer = %v, want ErrSteerUnsupported", err)
	}
	if n := g.callCount("capture-pane"); n != 0 {
		t.Fatal("an unsupported bridged steer fell back to tmux")
	}
}

// A bridged run whose mod owns its reports but is not connected right now
// cannot be steered by paste: the ack (its submit) would never be seen.
func TestSteerBridgeOwnedButDownIsTransient(t *testing.T) {
	g := newBridgeRig(t, "2.1.340")
	g.launch(t, "d-gap", "claude", "brief")
	g.hub.AddSubscriber(g.r.DispatchBridgeSubscriber(&reportLog{}))
	stream := g.connectAndAckOpening(t, "dispatch.d-gap")
	stream.Close()
	if !g.r.BridgeOwnsReports("d-gap") {
		t.Fatal("setup: the bridge does not own reports")
	}
	_, err := g.r.Steer(context.Background(), rigPane, "go left", func() error { return nil })
	if err == nil || !strings.Contains(err.Error(), "wait and retry") {
		t.Fatalf("Steer = %v, want a transient refusal", err)
	}
	if n := g.callCount("paste-buffer"); n != 0 {
		t.Fatal("a steer was pasted into a bridge-owned pane")
	}
}

// The dispatcher takes a runtime's ack as delivery: the steer is delivered
// (riding the turn it steered), with no harness turn of its own.
func TestSteerBridgedAckMarksDelivered(t *testing.T) {
	d, rt, id := startRunning(t, testConfig(), "claude")
	rt.runtimeAck = true
	res, err := d.Send(context.Background(), id, "go left")
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := d.Get(id)
	turn := turnByID(rec, res.TurnID)
	if !res.Delivered || !turn.Delivered || turn.Outcome != "" || turn.isBound() || turn.working() {
		t.Fatalf("result %+v, turn %+v; want delivered, open, unbound and not working", res, turn)
	}
	if d.runs[id].pendingSteer != "" {
		t.Fatal("a delivered steer still blocks the next one")
	}
}

func TestSteerBridgedAckTimeoutLostUndelivered(t *testing.T) {
	d, rt, id := startRunning(t, testConfig(), "claude")
	rt.steerErr = errSteerUnacked
	res, err := d.Send(context.Background(), id, "go left")
	if err == nil || !strings.Contains(err.Error(), "safe to retry") {
		t.Fatalf("send error = %v, want an undelivered, safe-to-retry error", err)
	}
	rec, _ := d.Get(id)
	if turn := turnByID(rec, res.TurnID); turn.Outcome != TurnLost || !strings.Contains(turn.Text, "safe to retry") {
		t.Fatalf("steer turn = %+v, want lost and safe to retry", turn)
	}
	if got := turnByID(rec, id+"#1"); got.Outcome != "" {
		t.Fatalf("steered turn = %+v, want it untouched", got)
	}
}

func TestSteerBridgedWrittenUnackedLostMayHaveRun(t *testing.T) {
	d, rt, id := startRunning(t, testConfig(), "claude")
	rt.steerErr = errSteerMayHaveRun
	res, err := d.Send(context.Background(), id, "go left")
	if err == nil || strings.Contains(err.Error(), "safe to retry") {
		t.Fatalf("send error = %v, want an error that does not call a retry safe", err)
	}
	rec, _ := d.Get(id)
	if turn := turnByID(rec, res.TurnID); turn.Outcome != TurnLost || !strings.Contains(turn.Text, "may not have run") || strings.Contains(turn.Text, "safe to retry") {
		t.Fatalf("steer turn = %+v, want lost with a may-have-run notice", turn)
	}
	if rec, _ := d.Get(id); rec.Status != StatusRunning {
		t.Fatalf("status = %s, want turn #1 still running", rec.Status)
	}
}

func TestSteerBridgedUnsupportedRejected(t *testing.T) {
	d, rt, id := startRunning(t, testConfig(), "claude")
	rt.steerErr = ErrSteerUnsupported
	res, err := d.Send(context.Background(), id, "go left")
	if !errors.Is(err, ErrSteerUnsupported) {
		t.Fatalf("send error = %v, want ErrSteerUnsupported", err)
	}
	rec, _ := d.Get(id)
	if turn := turnByID(rec, res.TurnID); turn.Outcome != TurnRejected {
		t.Fatalf("steer turn = %+v, want rejected", turn)
	}
}

// A steer is framed exactly as a follow-up is, and the steer turn records
// the framed text its submit will echo.
func TestSteerFramedLikeAFollowUp(t *testing.T) {
	d, rt, id := startRunning(t, testConfig(), "claude")
	rt.frame = func(m string) string { return "FRAMED: " + m }
	res, err := d.Send(context.Background(), id, "go left")
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := d.Get(id)
	if got := rt.steers(); len(got) != 1 || got[0] != "FRAMED: go left" || turnByID(rec, res.TurnID).Text != "FRAMED: go left" {
		t.Fatalf("steered %v, turn text %q; want the framed text", got, turnByID(rec, res.TurnID).Text)
	}
}
