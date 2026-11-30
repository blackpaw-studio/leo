package consult

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"sync"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/harness"
)

// fakeSessionUsage is a harness's native session record: it answers each
// read from a script and remembers what it was asked.
type fakeSessionUsage struct {
	mu  sync.Mutex
	out harness.InteractiveUsage
	err error
	// bySince, when set, answers each read from the time it is asked for, as
	// a real session record does.
	bySince func(since time.Time) harness.InteractiveUsage
	refs    []harness.UsageRef
	since   []time.Time
}

func (f *fakeSessionUsage) InteractiveUsage(_ context.Context, ref harness.UsageRef, since time.Time) (harness.InteractiveUsage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refs, f.since = append(f.refs, ref), append(f.since, since)
	if f.bySince != nil {
		return f.bySince(since), f.err
	}
	return f.out, f.err
}

func (f *fakeSessionUsage) set(in, out int64, cost *float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.out = harness.InteractiveUsage{Usage: &harness.Usage{InputTokens: harness.Int64(in), OutputTokens: harness.Int64(out), CostUSD: cost, Turns: harness.Int(1)}}
}

var usageRunStart = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

// interactiveUsageRun registers a live interactive run of harnessName whose
// session record is src (the only harness with a reader is pi).
func interactiveUsageRun(t *testing.T, harnessName string, src *fakeSessionUsage) (*Dispatcher, string) {
	t.Helper()
	d := NewDispatcher(newFakeRecorder())
	d.usageReader = func(name string) harness.InteractiveUsageReader {
		if name == "pi" {
			return src
		}
		return nil
	}
	id := "d-usage"
	s := &runState{
		record: Record{ID: id, Mode: ModeInteractive, Status: StatusQueued, Harness: harnessName, SessionID: "sess-1", Cwd: "/ws", StartedAt: usageRunStart},
		handle: nopHandle{}, done: make(chan struct{}),
		armedTurn: id + "#1", armedUntil: usageRunStart.Add(time.Hour),
		pendingCloses: map[string]pendingClose{},
	}
	s.record.Turns = []Turn{{TurnID: id + "#1", Source: TurnSourceOrchestrator}}
	d.now = func() time.Time { return usageRunStart.Add(time.Minute) }
	d.mu.Lock()
	d.runs[id] = s
	d.mu.Unlock()
	return d, id
}

func TestInteractiveReaderUsage(t *testing.T) {
	t.Run("interactive pi turn records tokens", func(t *testing.T) {
		src := &fakeSessionUsage{}
		d, id := interactiveUsageRun(t, "pi", src)
		cost := 0.25
		src.set(1200, 80, &cost)
		mustReport(t, d, id, hook(t, "UserPromptSubmit", "one"))
		mustReport(t, d, id, hook(t, "Stop", "one"))

		rec := recordOf(t, d, id)
		if len(rec.UsageInvocations) != 1 {
			t.Fatalf("invocations = %+v", rec.UsageInvocations)
		}
		inv := rec.UsageInvocations[0]
		if *inv.InputTokens != 1200 || *inv.OutputTokens != 80 || *inv.CostUSD != 0.25 || *inv.UsageTurns != 1 || inv.Completed {
			t.Fatalf("invocation = %+v", inv)
		}
		if *rec.InputTokens != 1200 || *rec.OutputTokens != 80 {
			t.Fatalf("record totals = %v/%v", *rec.InputTokens, *rec.OutputTokens)
		}
		if got := src.refs[0]; got.SessionID != "sess-1" || got.Workspace != "/ws" {
			t.Fatalf("ref = %+v", got)
		}
		if !src.since[0].Equal(usageRunStart) {
			t.Fatalf("since = %v, want the run's start", src.since[0])
		}
	})

	t.Run("a later turn replaces the invocation's totals instead of adding to them", func(t *testing.T) {
		src := &fakeSessionUsage{}
		d, id := interactiveUsageRun(t, "pi", src)
		src.set(1200, 80, nil)
		mustReport(t, d, id, hook(t, "UserPromptSubmit", "one"))
		mustReport(t, d, id, hook(t, "Stop", "one"))
		src.set(3000, 200, nil) // the session record's running total
		mustReport(t, d, id, hook(t, "UserPromptSubmit", "two"))
		mustReport(t, d, id, hook(t, "Stop", "two"))

		rec := recordOf(t, d, id)
		if len(rec.UsageInvocations) != 1 || *rec.InputTokens != 3000 || *rec.OutputTokens != 200 {
			t.Fatalf("record = %+v", rec)
		}
	})

	t.Run("the session ending completes the invocation", func(t *testing.T) {
		src := &fakeSessionUsage{}
		d, id := interactiveUsageRun(t, "pi", src)
		src.set(10, 2, nil)
		mustReport(t, d, id, hook(t, "UserPromptSubmit", "one"))
		mustReport(t, d, id, hook(t, "Stop", "one"))
		src.set(15, 3, nil)
		mustReport(t, d, id, hook(t, "SessionEnd", "one"))
		if inv := recordOf(t, d, id).UsageInvocations[0]; !inv.Completed || *inv.InputTokens != 15 {
			t.Fatalf("invocation = %+v", inv)
		}
	})

	t.Run("a harness without a reader records no usage and no empty invocation", func(t *testing.T) {
		src := &fakeSessionUsage{}
		d, id := interactiveUsageRun(t, "codex", src)
		src.set(1, 1, nil)
		mustReport(t, d, id, hook(t, "UserPromptSubmit", "one"))
		mustReport(t, d, id, hook(t, "Stop", "one"))
		if rec := recordOf(t, d, id); len(rec.UsageInvocations) != 0 || rec.InputTokens != nil || len(src.refs) != 0 {
			t.Fatalf("record = %+v reads=%d", rec, len(src.refs))
		}
	})

	t.Run("a record that cannot be read leaves the dispatch untouched", func(t *testing.T) {
		for name, err := range map[string]error{"not there yet": fs.ErrNotExist, "unreadable": errors.New("database is locked")} {
			t.Run(name, func(t *testing.T) {
				src := &fakeSessionUsage{err: err}
				d, id := interactiveUsageRun(t, "pi", src)
				mustReport(t, d, id, hook(t, "UserPromptSubmit", "one"))
				mustReport(t, d, id, hook(t, "Stop", "one"))
				if rec := recordOf(t, d, id); len(rec.UsageInvocations) != 0 || rec.InputTokens != nil {
					t.Fatalf("record = %+v", rec)
				}
			})
		}
	})

	t.Run("a session that recorded nothing leaves the dispatch untouched", func(t *testing.T) {
		src := &fakeSessionUsage{}
		d, id := interactiveUsageRun(t, "pi", src)
		mustReport(t, d, id, hook(t, "UserPromptSubmit", "one"))
		mustReport(t, d, id, hook(t, "Stop", "one"))
		if rec := recordOf(t, d, id); len(rec.UsageInvocations) != 0 {
			t.Fatalf("invocations = %+v", rec.UsageInvocations)
		}
	})

	t.Run("the payload's session id is used until the record has one", func(t *testing.T) {
		src := &fakeSessionUsage{}
		d, id := interactiveUsageRun(t, "pi", src)
		d.mu.Lock()
		d.runs[id].record.SessionID = ""
		d.mu.Unlock()
		src.set(5, 1, nil)
		b, _ := json.Marshal(map[string]string{"hook_event_name": "Stop", "turn_id": "one", "session_id": "from-hook"})
		mustReport(t, d, id, HookReport{EventID: "stop-hook", Payload: b})
		if len(src.refs) != 1 || src.refs[0].SessionID != "from-hook" {
			t.Fatalf("refs = %+v", src.refs)
		}
	})
}

// A reopened run continues the same session record, so each pane's
// invocation reads from its own start: the record total is the session's, not
// the earlier panes' history added again.
func TestReopenedRunReadsItsInvocationFromItsOwnStart(t *testing.T) {
	reopenedAt := usageRunStart.Add(time.Hour)
	// The session spent 1000 input before the reopen and 500 after it.
	src := &fakeSessionUsage{bySince: func(since time.Time) harness.InteractiveUsage {
		in := int64(1500)
		if !since.Before(reopenedAt.Add(-time.Second)) {
			in = 500
		}
		return harness.InteractiveUsage{Usage: &harness.Usage{InputTokens: harness.Int64(in), OutputTokens: harness.Int64(0)}}
	}}
	d := NewDispatcher(newFakeRecorder())
	d.usageReader = func(string) harness.InteractiveUsageReader { return src }
	d.now = func() time.Time { return reopenedAt }
	parked := Record{
		ID: "d-re", Kind: "dispatch", Mode: ModeInteractive, Harness: "pi", Status: StatusClosed, SessionID: "sess-1", StartedAt: usageRunStart,
		InputTokens: harness.Int64(1000), OutputTokens: harness.Int64(0),
		UsageInvocations: []InvocationUsage{{StartedAt: usageRunStart, InputTokens: harness.Int64(1000), OutputTokens: harness.Int64(0), Completed: true}},
	}
	state, err := d.reopenState(parked, reopenPlan{}, false, func() {})
	if err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	d.runs[parked.ID] = state
	d.mu.Unlock()

	mustReport(t, d, parked.ID, hook(t, "Stop", "one"))

	rec := recordOf(t, d, parked.ID)
	if *rec.InputTokens != 1500 || len(rec.UsageInvocations) != 2 || *rec.UsageInvocations[1].InputTokens != 500 {
		t.Fatalf("total = %v, invocations = %+v; want the session's 1500 (1000 + 500)", *rec.InputTokens, rec.UsageInvocations)
	}
	if got := src.since[len(src.since)-1]; !got.Equal(reopenedAt) {
		t.Fatalf("read since %v, want the reopen's start %v", got, reopenedAt)
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	var back Record
	if err := json.Unmarshal(raw, &back); err != nil || !back.UsageInvocations[1].StartedAt.Equal(reopenedAt) {
		t.Fatalf("the invocation's start must survive persistence: %+v err %v", back.UsageInvocations, err)
	}
}

// A late report from the pane a reopen replaced says nothing about the new
// invocation: its usage is not applied.
func TestRetiredSessionReportDoesNotWriteUsage(t *testing.T) {
	src := &fakeSessionUsage{}
	d, id := interactiveUsageRun(t, "pi", src)
	d.mu.Lock()
	d.runs[id].liveSession = "new-sess"
	d.mu.Unlock()
	src.set(9000, 900, nil)

	b, _ := json.Marshal(map[string]string{"hook_event_name": "Stop", "turn_id": "one", "session_id": "old-sess"})
	mustReport(t, d, id, HookReport{EventID: "late-stop", Payload: b})
	b, _ = json.Marshal(map[string]string{"hook_event_name": "SessionEnd", "session_id": "old-sess"})
	mustReport(t, d, id, HookReport{EventID: "late-end", Payload: b})

	if rec := recordOf(t, d, id); len(rec.UsageInvocations) != 0 || rec.InputTokens != nil {
		t.Fatalf("record = %+v", rec)
	}
}

func TestReopenUsageInvocation(t *testing.T) {
	cases := map[string]int{"claude": 1, "pi": 1, "codex": 0}
	for name, want := range cases {
		t.Run("reopen without a source records no {}: "+name, func(t *testing.T) {
			d := NewDispatcher(newFakeRecorder())
			d.usageReader = func(n string) harness.InteractiveUsageReader {
				if n == "pi" {
					return &fakeSessionUsage{}
				}
				return nil
			}
			rec := Record{ID: "d-re", Kind: "dispatch", Mode: ModeInteractive, Harness: name, Status: StatusClosed, SessionID: "s-1"}
			state, err := d.reopenState(rec, reopenPlan{}, false, func() {})
			if err != nil {
				t.Fatal(err)
			}
			if got := len(state.record.UsageInvocations); got != want {
				t.Fatalf("invocations = %d, want %d", got, want)
			}
		})
	}
}
