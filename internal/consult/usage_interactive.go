package consult

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/blackpaw-studio/leo/internal/harness"
)

// defaultUsageReader is the interactive usage reader of a registered harness,
// nil when it has none.
func defaultUsageReader(harnessName string) harness.InteractiveUsageReader {
	h, err := harness.Get(harnessName)
	if err != nil {
		return nil
	}
	r, _ := h.(harness.InteractiveUsageReader)
	return r
}

// recordsUsage reports whether an interactive run of harnessName reports
// usage at all: claude through its bridge and transcript, the others through
// their own session record. A run with no source keeps no invocation, which
// would only read as an empty measurement.
func (d *Dispatcher) recordsUsage(harnessName string) bool {
	return harnessName == "claude" || d.usageReader(harnessName) != nil
}

// sessionUsage is what a harness's own session record said about a run when
// one of its turns ended.
type sessionUsage struct {
	usage *harness.Usage
	// final marks the run's last report: its session ended.
	final bool
}

// readSessionUsage reads the run's session record for a Stop, interrupt or
// SessionEnd report, so the report can apply it. The read touches the
// filesystem, so it happens before the dispatcher's lock is taken. Anything
// short of a usable reading (no reader, no session yet, an unreadable
// record) is nil: the dispatch keeps the usage it has.
func (d *Dispatcher) readSessionUsage(s *runState, r HookReport) *sessionUsage {
	var p map[string]any
	if json.Unmarshal(r.Payload, &p) != nil {
		return nil
	}
	event := normalizeHookEvent(str(p, "hook_event_name"))
	if event != "stop" && event != "interrupt" && event != "sessionend" {
		return nil
	}
	d.mu.Lock()
	rec := cloneRecord(s.record)
	d.mu.Unlock()
	if rec.Mode != ModeInteractive || rec.Harness == "claude" {
		return nil
	}
	reader := d.usageReader(rec.Harness)
	if reader == nil {
		return nil
	}
	sessionID := rec.SessionID
	if sessionID == "" {
		sessionID = str(p, "session_id")
	}
	cwd := rec.Cwd
	if rec.Worktree != "" {
		cwd = rec.Worktree
	}
	got, err := reader.InteractiveUsage(d.daemonCtx, harness.UsageRef{SessionID: sessionID, Workspace: cwd}, invocationStart(rec))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "dispatch %s: reading %s usage: %v\n", rec.ID, rec.Harness, err)
		}
		return nil
	}
	if got.Usage == nil {
		return nil
	}
	return &sessionUsage{usage: got.Usage, final: event == "sessionend"}
}

// invocationStart is when the run's current invocation began: the session
// record outlives a pane, so each invocation reads only from its own start.
// A record from before starts were kept falls back to the run's.
func invocationStart(rec Record) time.Time {
	if n := len(rec.UsageInvocations); n > 0 && !rec.UsageInvocations[n-1].StartedAt.IsZero() {
		return rec.UsageInvocations[n-1].StartedAt
	}
	return rec.StartedAt
}

// applySessionUsageLocked records a session reading as the run's current
// invocation. The reading totals the whole session since the run started, so
// it replaces the invocation's earlier snapshot rather than adding to it.
func (d *Dispatcher) applySessionUsageLocked(s *runState, got *sessionUsage) {
	if got == nil || s.record.Status.Terminal() {
		return
	}
	if len(s.record.UsageInvocations) == 0 {
		d.beginUsageInvocationLocked(s)
	}
	d.applyUsageLocked(s, got.usage, got.final)
}
