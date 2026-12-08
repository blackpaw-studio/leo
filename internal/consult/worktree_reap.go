package consult

import (
	"fmt"
	"os"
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
	callWorktreeReaper(reap, rec.ID, rec.Worktree)
}

// callWorktreeReaper runs reap, containing a panic: a broken reaper must
// never stop the cleanup or release that called it.
func callWorktreeReaper(reap WorktreeReaper, label, worktree string) {
	if reap == nil || worktree == "" {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "dispatch %s: reaping worktree processes panicked: %v\n", label, r)
		}
	}()
	reap(label, worktree)
}
