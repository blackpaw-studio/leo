package consult

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// WorktreeReaper terminates the processes still running from inside
// worktree, a dispatch's isolated checkout, and logs what it killed under
// label. It must be bounded and must not fail the caller; nil disables it.
type WorktreeReaper func(label, worktree string)

// SetWorktreeReaper installs the reaper cleanup runs before it decides a
// worktree's fate.
func (d *Dispatcher) SetWorktreeReaper(reap WorktreeReaper) {
	d.mu.Lock()
	d.worktreeReaper = reap
	d.mu.Unlock()
}

// reapWorktree reaps the processes of rec's worktree. d.mu is held only to
// read the seam, never across the reap: a process that ignores SIGTERM would
// otherwise stall every dispatch operation for the grace period.
func (d *Dispatcher) reapWorktree(rec Record) {
	d.mu.Lock()
	reap := d.worktreeReaper
	d.mu.Unlock()
	callWorktreeReaper(reap, rec.ID, d.worktreesDir(), rec.Worktree)
}

// callWorktreeReaper runs reap for a worktree directly under managedDir,
// containing a panic: a broken reaper must never stop the cleanup or release
// that called it. A path that is not a real managed worktree is skipped and
// logged, since reaping is keyed on a persisted path that may be corrupt.
func callWorktreeReaper(reap WorktreeReaper, label, managedDir, worktree string) {
	if reap == nil || worktree == "" {
		return
	}
	if err := checkManagedWorktree(managedDir, worktree); err != nil {
		fmt.Fprintf(os.Stderr, "dispatch %s: not reaping worktree processes: %v\n", label, err)
		return
	}
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "dispatch %s: reaping worktree processes panicked: %v\n", label, r)
		}
	}()
	reap(label, worktree)
}

// checkManagedWorktree accepts worktree only when it is an absolute path
// directly under managedDir and is either a real directory (not a symlink)
// or already gone: the deleted-executable case still needs its processes
// reaped.
func checkManagedWorktree(managedDir, worktree string) error {
	if managedDir == "" {
		return errors.New("no managed worktrees directory")
	}
	clean := filepath.Clean(worktree)
	if !filepath.IsAbs(clean) {
		return fmt.Errorf("%q is not an absolute path", worktree)
	}
	if filepath.Dir(clean) != filepath.Clean(managedDir) {
		return fmt.Errorf("%q is not directly under %s", worktree, managedDir)
	}
	info, err := os.Lstat(clean)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("inspecting %q: %w", worktree, err)
	case !info.IsDir():
		return fmt.Errorf("%q is not a real directory (symlink or file)", worktree)
	}
	return nil
}
