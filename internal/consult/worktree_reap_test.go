package consult

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// reapCall is one worktree reap as the fake reaper saw it.
type reapCall struct {
	label, worktree string
	// existed is whether the directory was still on disk, and lockFree
	// whether the dispatcher-wide lock could be taken, at the time of the call.
	existed, lockFree bool
}

type reapRecorder struct {
	mu    sync.Mutex
	d     *Dispatcher
	calls []reapCall
	hook  func()
}

func installReaper(d *Dispatcher) *reapRecorder {
	r := &reapRecorder{d: d}
	d.SetWorktreeReaper(r.reap)
	return r
}

func (r *reapRecorder) reap(label, worktree string) {
	lockFree := r.d.mu.TryLock()
	if lockFree {
		r.d.mu.Unlock()
	}
	r.mu.Lock()
	r.calls = append(r.calls, reapCall{label: label, worktree: worktree, existed: dirExists(worktree), lockFree: lockFree})
	hook := r.hook
	r.mu.Unlock()
	if hook != nil {
		hook()
	}
}

func (r *reapRecorder) snapshot() []reapCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]reapCall(nil), r.calls...)
}

func requireOneReap(t *testing.T, r *reapRecorder, id, worktree string) {
	t.Helper()
	calls := r.snapshot()
	if len(calls) != 1 {
		t.Fatalf("reap calls = %+v, want exactly one", calls)
	}
	got := calls[0]
	if got.label != id || got.worktree != worktree {
		t.Fatalf("reaped %q %q, want %q %q", got.label, got.worktree, id, worktree)
	}
	if !got.existed {
		t.Fatal("the reap ran after the worktree was removed")
	}
	if !got.lockFree {
		t.Fatal("the reap ran while the dispatcher-wide lock was held")
	}
}

func seedReleasable(t *testing.T, id string, edit func(*Record)) (*Dispatcher, *reapRecorder, Record, string, string) {
	t.Helper()
	repo, stateDir := gitTestRepo(t), t.TempDir()
	rec := seedIsolated(t, repo, stateDir, id, func(r *Record) {
		r.Status, r.PaneID, r.WorktreeState = StatusIdle, "%7", WorktreePresent
		r.EndedAt = time.Time{}
		if edit != nil {
			edit(r)
		}
	})
	d := NewDispatcher(NewFileRecorder(stateDir))
	d.SetInteractiveRuntime(newPaneRuntime(true))
	return d, installReaper(d), rec, repo, stateDir
}

func TestReleaseReapsBeforeRemovingACleanWorktree(t *testing.T) {
	d, reaper, rec, _, _ := seedReleasable(t, "d-reap1", nil)

	got, err := d.Release(rec.ID)
	if err != nil {
		t.Fatal(err)
	}

	if got.WorktreeState != WorktreeRemoved || dirExists(rec.Worktree) {
		t.Fatalf("state=%q dir=%v", got.WorktreeState, dirExists(rec.Worktree))
	}
	requireOneReap(t, reaper, rec.ID, rec.Worktree)
}

func TestReleaseReapsEvenWhenTheDirtyWorktreeIsKept(t *testing.T) {
	d, reaper, rec, _, _ := seedReleasable(t, "d-reap2", nil)
	if err := os.WriteFile(filepath.Join(rec.Worktree, "wip.txt"), []byte("wip\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := d.Release(rec.ID)
	if err != nil {
		t.Fatal(err)
	}

	if got.WorktreeState != WorktreeKept {
		t.Fatalf("state=%q, want kept", got.WorktreeState)
	}
	requireOneReap(t, reaper, rec.ID, rec.Worktree)
}

func TestNoReapWhileThePaneIsAlive(t *testing.T) {
	d, reaper, rec, _, _ := seedReleasable(t, "d-reap3", nil)

	got := d.cleanupWorktree(rec.ID)

	if got.WorktreeState != WorktreeDeferred {
		t.Fatalf("state=%q, want deferred", got.WorktreeState)
	}
	if calls := reaper.snapshot(); len(calls) != 0 {
		t.Fatalf("reaped a worktree whose pane is alive: %+v", calls)
	}
}

func TestReleaseSurvivesAPanickingReaper(t *testing.T) {
	d, _, rec, _, _ := seedReleasable(t, "d-reap4", nil)
	d.SetWorktreeReaper(func(string, string) { panic("reaper blew up") })

	got, err := d.Release(rec.ID)
	if err != nil {
		t.Fatal(err)
	}

	if got.Status != StatusReleased || got.WorktreeState != WorktreeRemoved {
		t.Fatalf("status=%q worktree=%q; a failing reaper must not block the release", got.Status, got.WorktreeState)
	}
}

func TestRetentionExpiryReapsTheWorktree(t *testing.T) {
	repo, stateDir := gitTestRepo(t), t.TempDir()
	rec := seedIsolated(t, repo, stateDir, "d-reap5", func(r *Record) {
		r.Status, r.Retained, r.WorktreeState, r.SessionID = StatusClosed, true, WorktreePresent, "sess-1"
		r.EndedAt = retentionNow.Add(-resumableRetention - time.Minute)
	})
	d := retentionDispatcher(stateDir, retentionNow)
	reaper := installReaper(d)

	d.SweepRetention(retentionNow)

	requireOneReap(t, reaper, rec.ID, rec.Worktree)
}

func TestReconcileRestartReapsADeferredWorktree(t *testing.T) {
	repo, stateDir := gitTestRepo(t), t.TempDir()
	rec := seedIsolated(t, repo, stateDir, "d-reap6", func(r *Record) { r.Status, r.WorktreeState = StatusReleased, WorktreeDeferred })
	d := NewDispatcher(NewFileRecorder(stateDir))
	d.SetInteractiveRuntime(newPaneRuntime(false))
	reaper := installReaper(d)

	markInterruptedAndReconcile(t, d)

	requireOneReap(t, reaper, rec.ID, rec.Worktree)
}

func TestCancelReapsTheHeadlessWorktree(t *testing.T) {
	repo, stateDir := gitTestRepo(t), t.TempDir()
	d := worktreeDispatcher(t, stateDir, "sleep 30")
	reaper := installReaper(d)
	started, err := d.Start(context.Background(), testConfig(), Request{Template: "claude", Prompt: "q", Cwd: repo, Isolation: "worktree"})
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if rec, _ := d.Get(started.ID); rec.Status == StatusRunning {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	rec, err := d.Cancel(started.ID)
	if err != nil {
		t.Fatal(err)
	}

	requireOneReap(t, reaper, started.ID, rec.Worktree)
}

func TestPruneReapsBeforeRemovingAWorktree(t *testing.T) {
	repo, stateDir := gitTestRepo(t), t.TempDir()
	rec := seedIsolated(t, repo, stateDir, "d-reap7", func(r *Record) { r.Status = StatusReleased })
	var calls []reapCall
	reap := func(label, worktree string) {
		calls = append(calls, reapCall{label: label, worktree: worktree, existed: dirExists(worktree)})
	}

	report, err := PruneWorktrees(stateDir, PruneOptions{Reaper: reap})
	if err != nil {
		t.Fatal(err)
	}

	if !itemsByID(report)[rec.ID].Removed || dirExists(rec.Worktree) {
		t.Fatalf("worktree not pruned: %+v", itemsByID(report)[rec.ID])
	}
	if len(calls) != 1 || calls[0].label != rec.ID || calls[0].worktree != rec.Worktree || !calls[0].existed {
		t.Fatalf("reap calls = %+v, want one before removal", calls)
	}
}

func TestPruneDryRunDoesNotReap(t *testing.T) {
	repo, stateDir := gitTestRepo(t), t.TempDir()
	seedIsolated(t, repo, stateDir, "d-reap8", func(r *Record) { r.Status = StatusReleased })
	reap := func(string, string) { t.Fatal("a dry run reaped a process") }

	if _, err := PruneWorktrees(stateDir, PruneOptions{DryRun: true, Reaper: reap}); err != nil {
		t.Fatal(err)
	}
}

// reapGuardCases are worktree values a record must never get reaped for.
func TestReleaseSkipsTheReapForAnUnmanagedWorktreePath(t *testing.T) {
	home := t.TempDir()
	outside := filepath.Join(home, "elsewhere")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"home directory": home,
		"relative path":  "worktrees/d-guard",
		"outside dir":    outside,
		"root":           "/",
	} {
		t.Run(name, func(t *testing.T) {
			d, reaper, rec, _, stateDir := seedReleasable(t, "d-guard", nil)
			rewriteWorktree(t, stateDir, rec, path)

			if _, err := d.Release(rec.ID); err != nil {
				t.Fatal(err)
			}

			if calls := reaper.snapshot(); len(calls) != 0 {
				t.Fatalf("reaped %+v for an unmanaged worktree path", calls)
			}
		})
	}
}

func TestReleaseSkipsTheReapWhenTheWorktreeDirIsASymlink(t *testing.T) {
	d, reaper, rec, _, stateDir := seedReleasable(t, "d-guard-link", nil)
	target := t.TempDir()
	link := filepath.Join(stateDir, worktreesDirName, "d-guard-link-sym")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	rewriteWorktree(t, stateDir, rec, link)

	if _, err := d.Release(rec.ID); err != nil {
		t.Fatal(err)
	}

	if calls := reaper.snapshot(); len(calls) != 0 {
		t.Fatalf("reaped through a symlinked worktree dir: %+v", calls)
	}
}

func TestReleaseStillReapsAManagedWorktreeThatIsAlreadyGone(t *testing.T) {
	d, reaper, rec, _, _ := seedReleasable(t, "d-guard-gone", nil)
	if err := os.RemoveAll(rec.Worktree); err != nil {
		t.Fatal(err)
	}

	if _, err := d.Release(rec.ID); err != nil {
		t.Fatal(err)
	}

	calls := reaper.snapshot()
	if len(calls) != 1 || calls[0].worktree != rec.Worktree {
		t.Fatalf("reap calls = %+v, want one for the deleted managed path", calls)
	}
}

func TestPruneSkipsTheReapForAnUnmanagedWorktreePath(t *testing.T) {
	repo, stateDir := gitTestRepo(t), t.TempDir()
	rec := seedIsolated(t, repo, stateDir, "d-guard-prune", func(r *Record) { r.Status = StatusReleased })
	rewriteWorktree(t, stateDir, rec, t.TempDir())
	reap := func(label, worktree string) { t.Errorf("pruned reap of %q %q", label, worktree) }

	if _, err := PruneWorktrees(stateDir, PruneOptions{Reaper: reap}); err != nil {
		t.Fatal(err)
	}
}

// rewriteWorktree points rec's persisted worktree at path, as a corrupt or
// hand-edited record would.
func rewriteWorktree(t *testing.T, stateDir string, rec Record, path string) {
	t.Helper()
	rec.Worktree = path
	if err := writeRecord(Dir(stateDir), rec); err != nil {
		t.Fatal(err)
	}
}
