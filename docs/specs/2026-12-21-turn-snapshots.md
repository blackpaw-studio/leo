# Turn snapshots: per-turn diff, undo and redo (daemon)

Date: 2026-12-21 · Status: draft · Counterpart: leoterm `docs/specs/2026-12-21-per-turn-diff-undo.md` (feat/turn-diff, be9338fee), whose "Daemon contract" this implements.

## Goal

For each supervised agent, record what changed in its workspace during each of its last 10 turns. The app can show any of those diffs, undo the newest turn that hasn't been undone, and redo that undo until the agent's next turn starts. Undo and redo touch files only: they never move HEAD, rewrite commits, or change the user's index.

## Scope

- **Supported:** supervised agents on harnesses that report turn hooks: claude, codex and opencode. Their workspace must be a git work tree with at least one commit.
- **Out of scope:** dispatches; pi and agy (they report hooks only as dispatches); ignored files; undoing turns out of order; history across an agent rename (refs are keyed by name, so a renamed agent starts over).
- **Unsupported:** the routes return `unsupported` with one of these reasons: `not_git`, `no_commits`, `harness`, `disabled`.

## Storage

Everything lives in the workspace repo's refs. Nothing is stored in leo state:

```
refs/leo/turns/<agent>/<seq>/base     tree commit at turn start
refs/leo/turns/<agent>/<seq>/end      tree commit at turn end; its message is the metadata JSON
refs/leo/turns/<agent>/<seq>/preundo  tree commit taken just before an undo (present = undone)
```

- **Seq:** one more than the highest existing seq. A new agent starts at 1.
- **Pruning:** after each end snapshot, the daemon prunes every seq below the newest 10, using `update-ref --stdin` delete.
- **Metadata JSON (end commit message):** `{v:1, seq, agent, started_at, ended_at, outcome, prompt_preview, baseline, shared}`.
  - `outcome` is one of `completed`, `interrupted` or `failed`.
  - `baseline` is one of `prompt` (taken at turn start) or `previous_end` (the turn-start snapshot failed or timed out, so the previous turn's end was used).

## Snapshot procedure

The daemon builds every snapshot with a temp index, so the user's index is never touched:

1. Copy `.git/index` to a temp file; this keeps the stat cache, so large repos stay fast.
2. Run `GIT_INDEX_FILE=tmp git add -A`. Ignored files are excluded.
3. Run `git write-tree`, then `git commit-tree -p HEAD` with fixed author, committer and env.
4. Write the ref with `update-ref`.

Every git call goes through the hardened runner: no textconv, external diff, fsmonitor or hooks, and a 5 s timeout per command.

## Turn boundaries

These hang off the existing hook path (`/api/agent/hook`, turn observer):

- **Turn start:** UserPromptSubmit while the agent is idle (no open turn). The daemon takes a synchronous `base` snapshot with a 2 s budget.
  - On timeout or error, `base` = the previous turn's `end`, and `baseline` is set to `previous_end`. If there is no previous turn, the turn is not recorded.
  - A UserPromptSubmit while a turn is open (background-task notification, steering) is ignored.
- **Turn end:** Stop, Interrupt or StopFailure while a turn is open. The daemon takes the `end` snapshot asynchronously; the agent is idle by then, so there is no race.
- **Turn that never got an end hook** (claude interrupted without the bridge): the next turn-start snapshot also becomes this turn's `end`, with `outcome: interrupted`.
- **New turn start:** redo expires for every undone turn (see below).

## Shared flag

`shared` is true when, during the turn's window, another supervised agent or a non-isolated dispatch was working in the same git toplevel.

- The daemon tracks it with an in-memory per-toplevel activity tracker, fed by the same hook events and dispatch state.
- If the daemon restarts mid-turn, the information is lost. That turn's `shared` is then `true`, because the daemon can't know.

## Undo / redo

**State rules:**

- `undoable` applies only to the newest turn that is not undone. Undone turns always form a contiguous tail.
- `redoable` applies to the lowest-seq undone turn (the most recent undo), and only when no non-undone turn is newer than it.
- `paths(N)` = names changed between `base(N)` and `end(N)` (`diff-tree -r --no-renames`).

**Undo N:**

1. Check that N is undoable; otherwise refuse with `409 not_undoable`.
2. Take a `preundo` snapshot.
3. If any of `paths(N)` differ between `end(N)` and `preundo`, or the user's index entry for one of them matches none of HEAD, `base(N)` or `end(N)` (a staged change made after the turn), delete `preundo` and refuse with `409 drifted` and those paths.
4. Otherwise restore `paths(N)` from `base(N)`:
   - Use `GIT_INDEX_FILE=tmp git read-tree base` plus `checkout-index -f --` for paths present in base. File modes are preserved.
   - Remove paths absent from base, then remove any directories that become empty.

**Redo N:** the mirror image. Drift is checked against `base(N)`, then `paths(N)` are restored from `preundo`, and the `preundo` ref is deleted.

**Concurrency:** one mutex per toplevel serializes snapshots, undo and redo.

**Non-atomic restore:** a restore is not atomic. If it fails midway, the route returns `500 partial`. `preundo` is kept, so redo or a manual restore still works.

## HTTP API

Routes live on `/api/v1`, with socket twins that use the same paths.

- **GET routes:** `requireOperator`.
- **POST routes:** `requireOperatorToken`; on the socket, the existing socket trust.
- **Envelope:** the standard `apiResponse`.
- **Capability:** `turn_snapshots` is added to `observe.Features()`.

Turn carries `baseline_commit` and `end_commit` (snapshot commit SHAs; `end_commit` absent while running), which stay reachable through the refs for the last 10 turns. The Mac app reads diffs and full contents through its own commit-range path; the diff route is kept for other clients. The undo route never changes the user's index.

```
GET  /api/v1/agents/{name}/turns              → {supported, reason?, root?, turns:[Turn]}  root = absolute git toplevel  newest first, ≤10
GET  /api/v1/agents/{name}/turns/{seq}/diff   → TurnDiff
POST /api/v1/agents/{name}/turns/{seq}/undo   → {turn: Turn} | 409 {code: drifted|not_undoable, paths?}
POST /api/v1/agents/{name}/turns/{seq}/redo   → {turn: Turn} | 409 {code: drifted|not_redoable, paths?}
```

**Events:** on end, undo and redo, the daemon emits a new `agent_turns_changed {agent}` event, only after the refs are written, and also at turn start (redo expires, undoable moves). `turn_snapshots` is advertised everywhere `observe.Features()` is: the version payload and the event stream's `hello.features`. `baseline_commit`/`end_commit` are full object ids in the workspace repo's shared object store, readable from any of its worktrees. This lets the app refresh without polling.

## Config

`defaults.turn_snapshots` (bool, cascades to `templates.*`):

- Default `true`.
- When `false`, the routes report `unsupported: disabled` and no refs are written.

## Testing

Tests run against real git in temp repos; git is not mocked. They cover:

- **Snapshots:** untracked files, deletes, renames, mode changes, and that the user's index is byte-identical before and after.
- **Undo/redo:** undo stacking; drift refusal with the correct paths; redo, and redo expiry on a new turn.
- **Retention:** pruning to 10.
- **Boundaries:** the `previous_end` fallback, the missing-end-hook path, ignoring mid-turn UserPromptSubmit, and the `shared` flag.
- **Unsupported:** each unsupported reason.
- **Live:** a check on an isolated daemon (private LEO_HOME and TMUX_TMPDIR) with a claude agent over two turns.
