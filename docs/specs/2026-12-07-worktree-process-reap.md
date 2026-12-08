# Reap processes left in released dispatch worktrees — spec (2026-12-07)

Requested by leoterm, approved by Evan 2026-12-07.

## Problem
Processes started from a dispatch worktree can outlive the dispatch. One case: xcodebuild launches the debug
Leo.app through launchd (ppid 1), which escapes the pane and process-group kills. Leftover
swiftpm-testing-helper processes are another. Leo.app allows one instance per bundle id, so later test runs stall.

## Scope
Dispatch worktrees only. Agent worktree deletion (`internal/agent/manager.go`) is a follow-up.

## Behavior
When leo releases a dispatch or removes its managed worktree, it terminates every process whose
executable path is inside that worktree: SIGTERM first, then SIGKILL for any that survive `DefaultReapGrace`
(3 s, a named const, overridable on the reaper). It never signals a process whose executable is outside the worktree.
The reap runs even when the worktree is kept (dirty or unmerged): a released dispatch's processes are leftovers either way.

## Trigger points
- `consult.cleanupWorktreeWith`, the single path for dispatch worktree cleanup. Callers: Release / leo_release,
  retention sweep (`resumableRetention` 7d → `releaseExpired`), Collect/collectRun/collectDelivered, Cancel
  (`terminateReapAndCleanup`), Start failure paths, `launchWhenSlotFree` failure, `closeRecordedPane`, and
  `ReconcileRestart` → `cleanupRestartWorktree`. The reap goes after the "pane still alive → defer" guard and
  before the keep/remove assessment, so it runs whether the worktree is removed, kept or deferred.
- `consult.pruneApply` (`leo dispatch prune`), before each `removeWorktreeCheckout`, for removed and stale-record
  entries only. Orphan dirs (no record) are reported and left alone, so they are not reaped.
- Never while the dispatch's own pane or harness is alive.
- The reap must not run while holding the dispatcher-wide `d.mu` lock (a SIGTERM-ignoring process would stall
  every dispatch operation for the grace period).

## Before removal
The reap runs before `git worktree remove`, so the executable paths still resolve. After deletion, linux reports
`/proc/<pid>/exe` as `<path> (deleted)` and darwin's `proc_pidpath` may fail or return a stale path. For the
already-deleted case (`verdictGone`), use best-effort matching: strip ` (deleted)`, and match against both the
recorded path and the realpath of its nearest existing ancestor joined with the remaining path components.

## Matching
- Roots: `filepath.Clean(abs(worktree))` and `filepath.EvalSymlinks` of it. On macOS this covers both
  `/var/...` and `/private/var/...`.
- A process's exe path, and its EvalSymlinks result when that succeeds, matches a root R if it equals R or
  starts with `R + "/"`. That path-separator boundary keeps `/wt/run-1` from matching `/wt/run-10`.
- Skip pid ≤ 1, `os.Getpid()`, `os.Getppid()`, any pid whose exe equals the daemon's resolved
  `os.Executable()`, and any process that returns EPERM/ESRCH. Harness binaries (tmux, claude/node, codex)
  live outside the worktree, so the path rule already excludes them. The pid exclusions protect against
  a daemon that is itself running from a worktree build.
- Pid reuse: before sending SIGKILL, re-read the pid's exe and signal only if it still matches.

## Enumeration
- darwin: purego, following the `internal/machine/probe_darwin.go` bind pattern (Dlopen libSystem.B.dylib,
  Dlsym, RegisterFunc). Call `proc_listallpids(NULL,0)` for the count, then fill a buffer with headroom, then call
  `proc_pidpath(pid, buf, 4096)` for each pid. Missing symbols are an error, never a panic.
- linux: `os.ReadDir("/proc")` for the numeric entries, then `os.Readlink("/proc/<pid>/exe")`. Unreadable entries are skipped.
- Other OSes: no-op. purego must not be linked into the linux build.

## Failure handling and logging
The reap returns nothing that blocks cleanup: listing or kill errors are logged and the release continues.
It is bounded by grace + ~1 s. Logging goes through an injected `Logf`, which defaults to the consult package's
stderr style: `dispatch <id>: reaped pid <n> <exe> (SIGTERM|SIGKILL)` for each kill, and one line per error.
A clean reap with nothing found logs nothing.

## Testability
- Seam: `Lister` (`List() ([]Proc{PID int; Exe string}, error)`) plus a `signal(pid, sig) error` func,
  injected into a `Reaper`. Wire it to the Dispatcher with a setter, following `SetInteractiveRuntime`.
- Real-process tests on darwin and linux (no fake exec): copy the test binary into temp dir A and into temp dir B,
  start both as helper processes (`LEO_REAP_HELPER=sleep|ignore-term`). Reap A and assert A's process is gone and
  B's is still alive. A second case uses ignore-term to prove the SIGKILL escalation. Both use a short injected grace.
