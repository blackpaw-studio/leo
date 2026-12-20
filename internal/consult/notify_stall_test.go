package consult

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"
)

// startNotifyingRunning starts an interactive claude dispatch that notifies
// a claude caller, with its opening turn delivered and working.
func startNotifyingRunning(t *testing.T, now *time.Time, opts ...func(*Request)) (*Dispatcher, *fakeInteractiveRuntime, *fakeNotificationDelivery, string) {
	t.Helper()
	d := NewDispatcher(newFakeRecorder())
	d.now = sharedClock(now)
	rt := &fakeInteractiveRuntime{arm: true, empty: true}
	d.SetInteractiveRuntime(rt)
	delivery := &fakeNotificationDelivery{ready: true}
	d.SetNotificationDelivery(delivery)
	req := Request{Template: "claude", Prompt: "hello", Cwd: t.TempDir(), Mode: ModeInteractive, Kind: "dispatch", Name: "stuck", Role: "implement", CallerPaneID: "%9", CallerHarness: "claude", CallerSessionID: "$1"}
	for _, opt := range opts {
		opt(&req)
	}
	started, err := d.Start(context.Background(), testConfig(), req)
	if err != nil {
		t.Fatal(err)
	}
	waitForArmed(t, d, started.ID)
	reportAll(t, d, started.ID, claudeHook(t, "submit-1", "UserPromptSubmit", dispatchPreamble+" hello"))
	if rec := mustGet(t, d, started.ID); rec.Status != StatusRunning {
		t.Fatalf("setup: status=%s", rec.Status)
	}
	return d, rt, delivery, started.ID
}

func stallCalls(delivery *fakeNotificationDelivery) int {
	n := 0
	for _, call := range delivery.calls {
		if strings.Contains(call, "stalled on turn") {
			n++
		}
	}
	return n
}

func stallNotices(t *testing.T, d *Dispatcher, id string) map[string]Notification {
	t.Helper()
	notices := map[string]Notification{}
	for key, n := range mustGet(t, d, id).Notifications {
		if strings.HasPrefix(key, id+stallNoticeInfix) {
			notices[key] = n
		}
	}
	return notices
}

func TestStallNoticeKeyIsRunNotice(t *testing.T) {
	rec := Record{ID: "d1"}
	key := stallNoticeKey("d1", time.Unix(1700000000, 0))
	if key != "d1#stalled@1700000000" || !isStallNoticeKey(rec, key) || !isRunNoticeKey(rec, key) {
		t.Fatalf("key=%q stall=%v run=%v", key, isStallNoticeKey(rec, key), isRunNoticeKey(rec, key))
	}
	if isStallNoticeKey(rec, "d1#1") || isStallNoticeKey(rec, "d10#stalled@1") {
		t.Fatal("a turn key or another run's key read as a stall notice")
	}
}

// A running turn quiet past stalledAfter tells its caller once, naming the
// run, role, quiet time, turn and the ways out; later sweeps add nothing.
func TestStallNoticeFiresOnceAfterThreshold(t *testing.T) {
	start := time.Date(2026, time.December, 20, 12, 0, 0, 0, time.UTC)
	now := start
	d, _, delivery, id := startNotifyingRunning(t, &now)
	sweepAt(d, &now, start.Add(stalledAfter-time.Minute))
	if got := stallNotices(t, d, id); len(got) != 0 || len(delivery.calls) != 0 {
		t.Fatalf("notice before the threshold: %v calls=%q", got, delivery.calls)
	}
	sweepAt(d, &now, start.Add(stalledAfter))
	if got := stallNotices(t, d, id); len(got) != 1 || len(delivery.calls) != 1 {
		t.Fatalf("notices=%v calls=%q", got, delivery.calls)
	}
	for _, want := range []string{"dispatch " + id + " (stuck)", "implement", "stalled on turn 1", "quiet 10m", "leo_send_dispatch", "leo_cancel"} {
		if !strings.Contains(delivery.calls[0], want) {
			t.Fatalf("notice %q lacks %q", delivery.calls[0], want)
		}
	}
	for _, at := range []time.Duration{stalledAfter + time.Minute, 4 * time.Hour} {
		sweepAt(d, &now, start.Add(at))
	}
	if got := stallNotices(t, d, id); len(got) != 1 || len(delivery.calls) != 1 {
		t.Fatalf("a later sweep repeated the notice: %v calls=%q", got, delivery.calls)
	}
	if rec := mustGet(t, d, id); rec.Status != StatusRunning {
		t.Fatalf("the notice changed the run: status=%s", rec.Status)
	}
}

// Hook activity that resumes and then stops again is a new stall.
func TestStallNoticeRearmsAfterActivity(t *testing.T) {
	start := time.Date(2026, time.December, 20, 12, 0, 0, 0, time.UTC)
	now := start
	d, _, delivery, id := startNotifyingRunning(t, &now)
	sweepAt(d, &now, start.Add(stalledAfter))
	advanceClock(&now, time.Minute)
	reportAll(t, d, id, toolHook(t, "pre-1", "PreToolUse", "tool-1"), toolHook(t, "post-1", "PostToolUse", "tool-1"))
	resumed := now
	sweepAt(d, &now, resumed.Add(stalledAfter-time.Minute))
	if got := stallNotices(t, d, id); len(got) != 1 {
		t.Fatalf("notified before the new stall reached the threshold: %v", got)
	}
	sweepAt(d, &now, resumed.Add(stalledAfter))
	if got := stallNotices(t, d, id); len(got) != 2 || len(delivery.calls) != 2 {
		t.Fatalf("notices=%v calls=%q", got, delivery.calls)
	}
}

// An open tool call holds the long threshold, as the roster's stalled does.
func TestStallNoticeUsesLongThresholdForOpenToolOrPending(t *testing.T) {
	start := time.Date(2026, time.December, 20, 12, 0, 0, 0, time.UTC)
	now := start
	d, _, delivery, id := startNotifyingRunning(t, &now)
	reportAll(t, d, id, toolHook(t, "pre-1", "PreToolUse", "tool-1"))
	sweepAt(d, &now, start.Add(waitingStalledAfter-time.Minute))
	if got := stallNotices(t, d, id); len(got) != 0 {
		t.Fatalf("notice with a tool open before the long threshold: %v", got)
	}
	sweepAt(d, &now, start.Add(waitingStalledAfter))
	if got := stallNotices(t, d, id); len(got) != 1 || len(delivery.calls) != 1 {
		t.Fatalf("notices=%v calls=%q", got, delivery.calls)
	}
}

// A run blocked on the user's approval is not a stalled subagent.
func TestStallNoticeSuppressedWhileNeedsInput(t *testing.T) {
	start := time.Date(2026, time.December, 20, 12, 0, 0, 0, time.UTC)
	now := start
	d, _, delivery, id := startNotifyingRunning(t, &now)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.RequestPermission(ctx, id, permissionPayload(t, "Bash", map[string]any{"command": "ls"}), 24*time.Hour)
	}()
	waitForStatus(t, d, id, StatusNeedsInput)
	sweepAt(d, &now, start.Add(waitingStalledAfter))
	if got := stallNotices(t, d, id); len(got) != 0 || len(delivery.calls) != 0 {
		t.Fatalf("notice while needing input: %v calls=%q", got, delivery.calls)
	}
	cancel()
	<-done
}

// Time spent waiting on an approval is the user's: the stall clock restarts
// when the request clears.
func TestStallNoticeNotFiredRightAfterApprovalClears(t *testing.T) {
	start := time.Date(2026, time.December, 20, 12, 0, 0, 0, time.UTC)
	now := start
	d, _, delivery, id := startNotifyingRunning(t, &now)
	decision := requestAsync(t, context.Background(), d, id, 24*time.Hour)
	advanceClock(&now, 30*time.Minute)
	cleared := now
	rec := mustGet(t, d, id)
	if _, err := d.Decide(id, Decision{Behavior: "allow", RequestID: rec.NeedsInput.RequestID}); err != nil {
		t.Fatal(err)
	}
	receiveDecision(t, decision)
	sweepAt(d, &now, cleared.Add(stalledAfter-time.Minute))
	if got := stallNotices(t, d, id); len(got) != 0 || stallCalls(delivery) != 0 {
		t.Fatalf("notice right after the approval cleared: %v calls=%q", got, delivery.calls)
	}
	sweepAt(d, &now, cleared.Add(stalledAfter))
	if got := stallNotices(t, d, id); len(got) != 1 || stallCalls(delivery) != 1 {
		t.Fatalf("notices=%v calls=%q", got, delivery.calls)
	}
}

// A run that is settling is finishing on its own: no stall notice.
func TestStallNoticeSkipsSettling(t *testing.T) {
	start := time.Date(2026, time.December, 20, 12, 0, 0, 0, time.UTC)
	now := start
	d, _, delivery, id := startNotifyingRunning(t, &now)
	d.mu.Lock()
	s := d.runs[id]
	s.record.Status = StatusSettling
	s.settleDeadline = start.Add(24 * time.Hour)
	d.stallNoticeLocked(s, start.Add(stalledAfter))
	d.mu.Unlock()
	if got := stallNotices(t, d, id); len(got) != 0 || len(delivery.calls) != 0 {
		t.Fatalf("notice for a settling run: %v calls=%q", got, delivery.calls)
	}
}

// A leo_wait on the run already shows stalled in its result: hold the notice
// back, then send it once the wait ends with the run still stalled.
func TestStallNoticeHeldWhileAWaitCoversTheRun(t *testing.T) {
	start := time.Date(2026, time.December, 20, 12, 0, 0, 0, time.UTC)
	now := start
	d, _, delivery, id := startNotifyingRunning(t, &now)
	ctx, cancel := context.WithCancel(context.Background())
	waited := make(chan struct{})
	go func() { defer close(waited); d.Wait(ctx, []string{id}, 24*time.Hour) }()
	for !waitRegistered(d, id) {
		runtime.Gosched()
	}
	sweepAt(d, &now, start.Add(stalledAfter))
	if got := stallNotices(t, d, id); len(got) != 0 || len(delivery.calls) != 0 {
		t.Fatalf("notice while a wait covers the run: %v calls=%q", got, delivery.calls)
	}
	cancel()
	<-waited
	sweepAt(d, &now, start.Add(stalledAfter+stallSweepEvery))
	sweepAt(d, &now, start.Add(stalledAfter+2*stallSweepEvery))
	if got := stallNotices(t, d, id); len(got) != 1 || len(delivery.calls) != 1 {
		t.Fatalf("after the wait ended: notices=%v calls=%q", got, delivery.calls)
	}
}

// A caller that asked for no notifications gets a suppressed record only.
func TestStallNoticeSuppressedWithoutNotify(t *testing.T) {
	start := time.Date(2026, time.December, 20, 12, 0, 0, 0, time.UTC)
	now := start
	off := false
	d, _, delivery, id := startNotifyingRunning(t, &now, func(r *Request) { r.Notify = &off })
	sweepAt(d, &now, start.Add(stalledAfter))
	got := stallNotices(t, d, id)
	if len(got) != 1 || len(delivery.calls) != 0 {
		t.Fatalf("notices=%v calls=%q", got, delivery.calls)
	}
	for _, n := range got {
		if n.Disposition != NotificationSuppressed {
			t.Fatalf("notice=%+v", n)
		}
	}
}

// A waiting run that also passes the stall threshold gets both notices:
// quiet for 30m versus presumed stuck.
func TestStallNoticeAlongsideWaitingNotice(t *testing.T) {
	start := time.Date(2026, time.December, 20, 12, 0, 0, 0, time.UTC)
	now := start
	d, _, delivery, id := startNotifyingWaiting(t, &now, "the loop is running")
	sweepAt(d, &now, start.Add(waitingNoticeAfter))
	sweepAt(d, &now, start.Add(waitingStalledAfter))
	if w, s := waitingNotices(t, d, id), stallNotices(t, d, id); len(w) != 1 || len(s) != 1 || len(delivery.calls) != 2 {
		t.Fatalf("waiting=%v stall=%v calls=%q", w, s, delivery.calls)
	}
}

// A pending stall notice is dropped, not delivered, when its run ends before
// the send.
func TestStallNoticeDroppedWhenRunEnds(t *testing.T) {
	start := time.Date(2026, time.December, 20, 12, 0, 0, 0, time.UTC)
	now := start
	d, _, delivery, id := startNotifyingRunning(t, &now)
	delivery.ready = false
	sweepAt(d, &now, start.Add(stalledAfter))
	if got := stallNotices(t, d, id); len(got) != 1 {
		t.Fatalf("setup: %v", got)
	}
	if _, err := d.Cancel(id); err != nil {
		t.Fatal(err)
	}
	delivery.ready = true
	d.SweepNotifications(context.Background())
	for key, n := range stallNotices(t, d, id) {
		if n.Disposition != NotificationSuppressed {
			t.Fatalf("notice %s=%+v", key, n)
		}
	}
	for _, call := range delivery.calls {
		if strings.Contains(call, "stalled on turn") {
			t.Fatalf("delivered a stall notice for an ended run: %q", delivery.calls)
		}
	}
}

// A pending stall notice is dropped when hook activity resumes before the
// send: the run is no longer stalled.
func TestStallNoticeDroppedWhenActivityResumes(t *testing.T) {
	start := time.Date(2026, time.December, 20, 12, 0, 0, 0, time.UTC)
	now := start
	d, _, delivery, id := startNotifyingRunning(t, &now)
	delivery.ready = false
	sweepAt(d, &now, start.Add(stalledAfter))
	reportAll(t, d, id, toolHook(t, "pre-1", "PreToolUse", "tool-1"), toolHook(t, "post-1", "PostToolUse", "tool-1"))
	delivery.ready = true
	d.SweepNotifications(context.Background())
	for _, call := range delivery.calls {
		if strings.Contains(call, "stalled on turn") {
			t.Fatalf("delivered a stale stall notice: %q", delivery.calls)
		}
	}
	for key, n := range stallNotices(t, d, id) {
		if n.Disposition != NotificationSuppressed {
			t.Fatalf("notice %s=%+v", key, n)
		}
	}
}

// A stall notice carries no turn result and is not a result delivered: it is
// the header alone, and never collects or releases the run.
func TestStallNoticeDeliveredHeaderOnlyAndDoesNotRelease(t *testing.T) {
	start := time.Date(2026, time.December, 20, 12, 0, 0, 0, time.UTC)
	now := start
	on := true
	d, rt, delivery, id := startNotifyingRunning(t, &now, func(r *Request) { r.ReleaseOnFinish = &on })
	sweepAt(d, &now, start.Add(stalledAfter))
	if len(delivery.calls) != 1 || strings.Contains(delivery.calls[0], inlineBegin) {
		t.Fatalf("calls=%q", delivery.calls)
	}
	rec := mustGet(t, d, id)
	for key := range stallNotices(t, d, id) {
		d.collectAcked(rec, key)
	}
	if rec := mustGet(t, d, id); rec.Status != StatusRunning || rt.killCount() != 0 {
		t.Fatalf("a stall notice's ack moved the run: status=%s kills=%d", rec.Status, rt.killCount())
	}
}

// A follow-up opens a fresh turn on a run whose last hook was long ago: the
// quiet clock is the turn's own, so no notice fires until the new turn has
// itself been silent for the threshold, and then exactly one does.
func TestStallNoticeMeasuresAFollowUpTurnFromItsOwnStart(t *testing.T) {
	start := time.Date(2026, time.December, 20, 12, 0, 0, 0, time.UTC)
	now := start
	d, _, delivery, id := startNotifyingRunning(t, &now)
	reportAll(t, d, id, claudeStop(t, "stop-1", "done", map[string]any{"background_tasks": []any{}, "session_crons": []any{}}))
	if rec := idleRecord(t, d, id); rec.Status != StatusIdle {
		t.Fatalf("setup: status=%s", rec.Status)
	}
	sendAt := start.Add(30 * time.Minute)
	advanceClock(&now, 30*time.Minute)
	if _, err := d.Send(context.Background(), id, "next"); err != nil {
		t.Fatal(err)
	}
	sweepAt(d, &now, sendAt.Add(5*time.Second))
	if got := stallNotices(t, d, id); len(got) != 0 || stallCalls(delivery) != 0 {
		t.Fatalf("notice right after a follow-up: %v calls=%q", got, delivery.calls)
	}
	sweepAt(d, &now, sendAt.Add(stalledAfter))
	sweepAt(d, &now, sendAt.Add(stalledAfter+stallSweepEvery))
	if got := stallNotices(t, d, id); len(got) != 1 || stallCalls(delivery) != 1 {
		t.Fatalf("notices=%v calls=%q", got, delivery.calls)
	}
	if !strings.Contains(delivery.calls[len(delivery.calls)-1], "stalled on turn 2 · quiet 10m") {
		t.Fatalf("calls=%q", delivery.calls)
	}
}
