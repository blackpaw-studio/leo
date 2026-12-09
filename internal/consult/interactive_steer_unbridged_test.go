package consult

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// steerFixture is one scenario captured from a live claude (see
// testdata/steer/README.md): its hook payloads in arrival order and its
// transcript excerpt.
type steerFixture struct {
	hooks      []map[string]any
	transcript []map[string]any
}

func loadSteerFixture(t *testing.T, name string) steerFixture {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "steer", name+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var fx steerFixture
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var row map[string]any
		if err := json.Unmarshal(sc.Bytes(), &row); err != nil {
			t.Fatal(err)
		}
		switch row["kind"] {
		case "hook":
			fx.hooks = append(fx.hooks, row)
		case "transcript":
			delete(row, "kind")
			fx.transcript = append(fx.transcript, row)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return fx
}

// writeSteerTranscript writes rows as a claude transcript and returns its path.
func writeSteerTranscript(t *testing.T, rows []map[string]any) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	var b strings.Builder
	for _, row := range rows {
		line, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// steerRun is an unbridged claude dispatch driven by a fixture's hooks.
type steerRun struct {
	d       *Dispatcher
	rt      *steeringFakeRuntime
	id      string
	steerID string
	stops   []string // each Stop's last_assistant_message, in order
}

// isSteerPrompt marks the fixture prompts leo sent as a steer.
func isSteerPrompt(prompt string) bool { return strings.HasPrefix(prompt, "STEER-") }

// hookPayload is fixture hook row as the claude shell hook posts it, its
// transcript path pointing at transcript.
func hookPayload(t *testing.T, row map[string]any, transcript string) HookReport {
	t.Helper()
	p := map[string]any{"hook_event_name": row["event"], "transcript_path": transcript}
	for _, k := range []string{"session_id", "prompt_id", "prompt", "last_assistant_message", "tool_name", "background_tasks"} {
		if v, ok := row[k]; ok {
			p[k] = v
		}
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return HookReport{EventID: fmt.Sprintf("%v-%v", row["event"], row["ms"]), Payload: b}
}

// startSteerRun starts an unbridged claude dispatch whose opening is the
// fixture's first prompt, armed for its submit.
func startSteerRun(t *testing.T, opts ...func(*Dispatcher, *Request)) *steerRun {
	t.Helper()
	d := NewDispatcher(newFakeRecorder())
	rt := &steeringFakeRuntime{fakeInteractiveRuntime: &fakeInteractiveRuntime{arm: true, empty: true}, ackSteer: true}
	d.SetInteractiveRuntime(rt)
	req := Request{Template: "claude", Prompt: "opening", Cwd: t.TempDir(), Mode: ModeInteractive}
	for _, opt := range opts {
		opt(d, &req)
	}
	started, err := d.Start(context.Background(), testConfig(), req)
	if err != nil {
		t.Fatal(err)
	}
	waitForArmed(t, d, started.ID)
	return &steerRun{d: d, rt: rt, id: started.ID}
}

// play reports hooks in order. Just before a steer prompt's submit it sends
// that prompt to the running dispatch as leo would; edit, when set, may
// rewrite each row first.
func (r *steerRun) play(t *testing.T, hooks []map[string]any, transcript string) {
	t.Helper()
	for _, row := range hooks {
		if row["event"] == "UserPromptSubmit" && isSteerPrompt(fmt.Sprint(row["prompt"])) {
			res, err := r.d.Send(context.Background(), r.id, fmt.Sprint(row["prompt"]))
			if err != nil {
				t.Fatalf("steer: %v", err)
			}
			if res.SteeredInto != r.id+"#1" {
				t.Fatalf("steer = %+v, want it steered into turn #1", res)
			}
			r.steerID = res.TurnID
		}
		if row["event"] == "Stop" {
			r.stops = append(r.stops, fmt.Sprint(row["last_assistant_message"]))
		}
		if err := r.d.Report(r.id, hookPayload(t, row, transcript)); err != nil {
			t.Fatal(err)
		}
	}
}

func (r *steerRun) record(t *testing.T) Record {
	t.Helper()
	rec, err := r.d.Get(r.id)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

// playFixture plays the whole of fixture name on a fresh run.
func playFixture(t *testing.T, name string) *steerRun {
	t.Helper()
	fx := loadSteerFixture(t, name)
	r := startSteerRun(t)
	r.play(t, fx.hooks, writeSteerTranscript(t, fx.transcript))
	return r
}

func wantTurn(t *testing.T, rec Record, id string, outcome TurnOutcome, text string) Turn {
	t.Helper()
	got := turnByID(rec, id)
	if got.Outcome != outcome || got.Text != text {
		t.Fatalf("turn %s = outcome %q text %q, want %q %q", id, got.Outcome, got.Text, outcome, text)
	}
	return got
}

func TestSteerUnbridgedFoldedResolvesWithStopN(t *testing.T) {
	r := playFixture(t, "folded")
	rec := r.record(t)
	steer := wantTurn(t, rec, r.steerID, TurnFinished, "BANANA\nDONE")
	wantTurn(t, rec, r.id+"#1", TurnFinished, "BANANA\nDONE")
	if steer.SteerFate != steerFolded || rec.Status != StatusIdle || len(rec.Turns) != 2 {
		t.Fatalf("steer fate %q, status %s, %d turns; want folded, idle, two turns", steer.SteerFate, rec.Status, len(rec.Turns))
	}
}

func TestSteerUnbridgedDrainedResolvesWithSecondStop(t *testing.T) {
	fx := loadSteerFixture(t, "drained")
	r := startSteerRun(t)
	path := writeSteerTranscript(t, fx.transcript)
	firstStop := 0
	for i, h := range fx.hooks {
		if h["event"] == "Stop" {
			firstStop = i
			break
		}
	}
	r.play(t, fx.hooks[:firstStop+1], path)
	rec := r.record(t)
	wantTurn(t, rec, r.id+"#1", TurnFinished, r.stops[0])
	if steer := turnByID(rec, r.steerID); steer.Outcome != "" || steer.SteerFate != steerDrained || rec.Status != StatusRunning {
		t.Fatalf("after Stop #1: steer %+v, status %s; want it open and drained, the run running", steer, rec.Status)
	}
	// The drained steer runs a whole turn: it holds the slot turn #1 held.
	if got := r.d.slots.InUse(); got != 1 || !turnByID(rec, r.steerID).SlotHeld {
		t.Fatalf("slots in use = %d, steer slot held %v; want the drained steer holding #1's slot", got, turnByID(rec, r.steerID).SlotHeld)
	}
	r.play(t, fx.hooks[firstStop+1:], path)
	rec = r.record(t)
	wantTurn(t, rec, r.steerID, TurnFinished, r.stops[1])
	wantTurn(t, rec, r.id+"#1", TurnFinished, r.stops[0])
	if rec.Status != StatusIdle || len(rec.Turns) != 2 {
		t.Fatalf("status %s, %d turns; want idle with no turn opened for the drained Stop", rec.Status, len(rec.Turns))
	}
	if got := r.d.slots.InUse(); got != 0 {
		t.Fatalf("slots in use = %d after the drained steer's Stop, want 0", got)
	}
}

// Should a drained steer's Stop carry the steered turn's own prompt_id (the
// fixtures show a new one), it is still the steer's.
func TestSteerUnbridgedDrainedStopUnderClosedKey(t *testing.T) {
	fx := loadSteerFixture(t, "drained")
	for _, h := range fx.hooks {
		h["prompt_id"] = "prompt-1"
	}
	r := startSteerRun(t)
	r.play(t, fx.hooks, writeSteerTranscript(t, fx.transcript))
	rec := r.record(t)
	wantTurn(t, rec, r.steerID, TurnFinished, r.stops[1])
	wantTurn(t, rec, r.id+"#1", TurnFinished, r.stops[0])
	if rec.Status != StatusIdle {
		t.Fatalf("status = %s, want idle", rec.Status)
	}
}

// A steer is leo's send, not a person typing: its submit never marks the
// run steered, folded or drained. A person's queued prompt still does.
func TestSteerUnbridgedNotSteered(t *testing.T) {
	for _, name := range []string{"folded", "drained", "escape-queued"} {
		if rec := playFixture(t, name).record(t); rec.Steered {
			t.Fatalf("%s: the run reads steered by leo's own steer", name)
		}
	}
	if rec := playFixture(t, "queued-human").record(t); !rec.Steered {
		t.Fatal("a person's queued prompt no longer steers the run")
	}
}

// A steer pasted over a person's already-queued prompt folds with it into
// the same Stop.
func TestSteerOverQueuedHumanMessage(t *testing.T) {
	r := playFixture(t, "queued-human")
	rec := r.record(t)
	steer := wantTurn(t, rec, r.steerID, TurnFinished, "APPLE\nPLUM\nDONE")
	wantTurn(t, rec, r.id+"#1", TurnFinished, "APPLE\nPLUM\nDONE")
	if steer.SteerFate != steerFolded || rec.Status != StatusIdle {
		t.Fatalf("steer fate %q, status %s; want folded, idle", steer.SteerFate, rec.Status)
	}
}

// Escape with a steer queued: claude interrupts the turn and runs the steer
// as the next one, whose Stop (under a new id, no submit before it) is the
// steer's result. It is not interrupted; the turn it steered is.
func TestSteerUnbridgedEscapeDrainsAsNextTurn(t *testing.T) {
	r := playFixture(t, "escape-queued")
	rec := r.record(t)
	steer := wantTurn(t, rec, r.steerID, TurnFinished, r.stops[0])
	if steer.SteerFate != steerDrained {
		t.Fatalf("steer fate = %q, want drained", steer.SteerFate)
	}
	if got := turnByID(rec, r.id+"#1"); got.Outcome != TurnInterrupted {
		t.Fatalf("steered turn = %+v, want interrupted", got)
	}
	if got := r.d.slots.InUse(); got != 0 {
		t.Fatalf("slots in use = %d, want 0", got)
	}
	if rec.Status != StatusIdle {
		t.Fatalf("status = %s, want idle", rec.Status)
	}
}

// A steer whose submit is never seen within the ack window was not
// delivered: it resolves lost, safe to retry, and the next steer may go.
func TestSteerArmExpiryLostUndelivered(t *testing.T) {
	now := time.Date(2026, time.December, 8, 12, 0, 0, 0, time.UTC)
	d, _, id := startRunning(t, testConfig(), "claude")
	d.now = sharedClock(&now)
	rtSteer := d.interactiveRuntime.(*steeringFakeRuntime)
	rtSteer.ackSteer = true
	res, err := d.Send(context.Background(), id, "go left")
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(ackTimeout)
	d.Sweep(now)
	rec, _ := d.Get(id)
	if turn := turnByID(rec, res.TurnID); turn.Outcome != TurnLost || !strings.Contains(turn.Text, "safe to retry") {
		t.Fatalf("steer = %+v, want lost and safe to retry", turn)
	}
	if got := turnByID(rec, id+"#1"); got.Outcome != "" || rec.Status != StatusRunning {
		t.Fatalf("steered turn = %+v, status %s; want it still running", got, rec.Status)
	}
	if _, err := d.Send(context.Background(), id, "go right"); err != nil {
		t.Fatalf("next steer after expiry: %v", err)
	}
}

// A steer folded into a turn per its transcript stays folded when the
// transcript cannot be read: it resolves with that turn's Stop rather than
// hang open.
func TestSteerUnbridgedUnreadableTranscriptFolds(t *testing.T) {
	fx := loadSteerFixture(t, "drained")
	r := startSteerRun(t)
	r.play(t, fx.hooks, filepath.Join(t.TempDir(), "missing.jsonl"))
	rec := r.record(t)
	steer := wantTurn(t, rec, r.steerID, TurnFinished, r.stops[0])
	if steer.SteerFate != steerFolded {
		t.Fatalf("steer fate = %q, want folded", steer.SteerFate)
	}
}

func TestSteerFoldedInTranscript(t *testing.T) {
	for _, tc := range []struct {
		fixture, text string
		want          bool
	}{
		{"folded", "STEER-A: after the sleeps, also say BANANA before DONE.", true},
		{"queued-human", "STEER-C: also say PLUM before DONE.", true},
		{"drained", "STEER-B: end the essay with the exact word KUMQUAT.", false},
		{"escape-queued", "STEER-D: also say CHERRY before DONE.", false},
	} {
		path := writeSteerTranscript(t, loadSteerFixture(t, tc.fixture).transcript)
		got, err := steerFoldedInTranscript(readTranscriptFrom, path, tc.text)
		if err != nil || got != tc.want {
			t.Fatalf("%s: folded = %v, %v; want %v", tc.fixture, got, err, tc.want)
		}
	}
	path := writeSteerTranscript(t, loadSteerFixture(t, "folded").transcript)
	if _, err := steerFoldedInTranscript(readTranscriptFrom, path, "never sent"); err == nil {
		t.Fatal("a steer missing from the transcript read as decided")
	}
}

// A delivered steer still riding the turn it steered is no turn of its own:
// it is never the turn a later steer goes into, never a fallback Stop's
// owner, and never what an id-less Stop closes.
func TestRidingSteerIsNoTurnOfItsOwn(t *testing.T) {
	d, _, id := startRunning(t, testConfig(), "claude")
	first, err := d.Send(context.Background(), id, "first")
	if err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	s := d.runs[id]
	d.deliverTurnLocked(s, first.TurnID, "")
	last := lastWorkingTurnLocked(s)
	working := len(workingTurnsLocked(s))
	d.mu.Unlock()
	if last == nil || last.TurnID != id+"#1" || working != 1 {
		t.Fatalf("last working = %v, %d working; want only #1", last, working)
	}
	second, err := d.Send(context.Background(), id, "second")
	if err != nil || second.SteeredInto != id+"#1" {
		t.Fatalf("second steer = %+v, %v; want it steered into #1", second, err)
	}
	// An id-less Stop in a run that has shown ids closes #1, not a steer.
	_ = d.Report(id, hookWithPrompt(t, "Stop", "", ""))
	rec, _ := d.Get(id)
	if got := turnByID(rec, id+"#1"); got.Outcome != TurnFinished {
		t.Fatalf("#1 = %+v, want it closed by the id-less Stop", got)
	}
	if got := turnByID(rec, first.TurnID); got.Outcome != "" && got.SteerFate != steerFolded {
		t.Fatalf("riding steer = %+v, want it open or folded, never closed as a turn of its own", got)
	}
}
