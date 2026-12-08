# Worktree process reap — implementation plan (2026-12-07)

Spec: docs/specs/2026-12-07-worktree-process-reap.md (the spec wins on conflict). TDD throughout.

## 1. Package `internal/procreap`, matching logic
Files: `procreap.go` (no build tag), `main_test.go` (`os.Exit(testenv.Main(m))`, required by
`testenv/coverage_test.go`), `match_test.go`.
API: `type Proc struct{PID int; Exe string}`, `type Lister interface{ List() ([]Proc, error) }`,
`func Roots(worktree string) []string`, `func Matches(exe string, roots []string) bool`.
Failing tests first, table-driven: exact root match; child path match; `/wt/run-1` vs `/wt/run-10` sibling does
not match; `/var` vs `/private/var` via EvalSymlinks on a temp dir; ` (deleted)` suffix stripped; gone root
resolved through its nearest existing ancestor.

## 2. Reaper with fake lister and signal
`reaper.go`: `type Reaper struct{ Lister Lister; Signal func(int, syscall.Signal) error; Grace time.Duration;
Poll time.Duration; Logf func(string, ...any); Self func() []int; SelfExe string }`,
`func New(logf) *Reaper` (OS defaults), `func (r *Reaper) Reap(label, worktree string) []Result`.
Failing tests (fake lister and signal, injected short Grace and Poll, no wall-clock sleeps beyond Poll):
TERM sent only to matches; self, ppid, pid 1 and SelfExe are excluded; a survivor at grace gets KILL only if its
exe still matches (pid reuse → no KILL); a lister error is logged and returns empty without panicking; EPERM is skipped.

## 3. OS listers
`lister_darwin.go`: purego bind copied from `internal/machine/probe_darwin.go:94-127`
(`proc_listallpids`, `proc_pidpath`, PROC_PIDPATHINFO_MAXSIZE 4096). `lister_linux.go`: /proc readlink.
`lister_other.go` (`!darwin && !linux`): an empty lister, which makes Reap a no-op.
Failing test `lister_test.go` (darwin || linux): List() contains our own pid with exe == resolved os.Executable().
Real-process test `reap_real_test.go` (darwin || linux): copy the test binary into tmp A and tmp B, start both,
Reap(A) with Grace 200 ms, assert A exited (cmd.Wait in a goroutine, so zombies are reaped) and B is still running;
then the ignore-term variant asserts SIGKILL. Clean up B with t.Cleanup.
Check: `GOOS=linux go list -deps ./cmd/leo | grep purego` prints nothing.

## 4. Wire into consult
Check first: whether `cleanupWorktreeWith` runs under the dispatcher-wide `d.mu` (release.go:76 `releaseLocked`).
If it does, capture (id, worktree) under the lock and run the reap before taking the lock or after releasing it,
and still before `git worktree remove`.
Files: `internal/consult/consult.go` (add a `reaper interface{ Reap(label, wt string) }` field and
`SetWorktreeReaper`; nil means no-op), `worktree.go` (call it after the pane-alive guard, before assessment),
`prune.go` (call it before `removeWorktreeCheckout` at :302), `internal/web/consult_runtime.go:74-84`
(`SetWorktreeReaper(procreap.New(logf))`).
Failing tests (fake reaper recording calls): Release of a clean run reaps then removes, in that order; Release of a
kept dirty run still reaps; a live pane causes no reap; Cancel, retention expiry and ReconcileRestart each reap once;
prune of an orphan dir reaps; a reaper that panics or errors does not stop the release (recover inside the call).

## 5. Docs
Add a short "Leftover processes" note to the dispatch docs (docs/configuration/*dispatch*): what gets
killed, the 3 s grace, and the log line.

## Verification
- `go test -race ./internal/procreap/ ./internal/consult/ ./internal/web/`
- `env -u TMUX go test -race ./internal/procreap/ ./internal/consult/`
- `make lint`
- `make test` (full suite, once at the merge gate; check load average first; use `heavy` if slow)
- `env -i HOME=$HOME PATH=$PATH TMUX_TMPDIR=$(mktemp -d) make e2e` (only in this form, never from a dispatch pane)
- Live check on an isolated test daemon (separate LEO_HOME; never restart production): dispatch with isolation
  worktree that runs a copied `sleep` from inside the worktree under `nohup`, leo_release it, confirm the process is
  gone, a control `sleep` outside the worktree survives, and the log line appears.
- Review: `review.concurrency`, bar P0/P1 plus anything a realistic workload can hit.
