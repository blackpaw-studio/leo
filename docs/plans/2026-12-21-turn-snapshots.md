# Plan: turn snapshots (daemon)

Spec: `docs/specs/2026-12-21-turn-snapshots.md` at 85c1376e, including both addenda. The spec wins over this plan, except for the deviations listed under **Decisions to confirm**.

## Findings that shape the design

- **The turn-start hook blocks the harness.** Claude's and codex's `UserPromptSubmit` report hooks are synchronous. In `claude/settings.go` only the Bash `PreToolUse` hook is async. The opencode plugin awaits its report.
- **The relay has its own deadline.** `leo dispatch report` allows 3 s per attempt, 5 s in total, with 3 tries (`internal/cli/dispatch.go:342,436`). Lock wait, snapshot and fallback must therefore finish in under 3 s. A retried submit must be a no-op.
- **`observe.ExecCommandRunner` doesn't fit.** It has no stdin, drops stderr, and has a 2 s `WaitDelay` that could double the budget. `git.ExecGit` mixes stderr into stdout and isn't hardened. `internal/turns` gets its own runner.
- **The spec doesn't say how to tell a mid-turn submit from a new turn after a lost end hook.** The harness ids do:
  - A queued claude prompt reuses the running turn's `prompt_id` (`consult/interactive_ids.go:215-221`).
  - Codex sends `turn_id`.
- **`ResolveHandle` refuses stopped agents, and `agent.Record` has no harness.** Look agents up through `agentstore.Load`, which has `Harness`, `Workspace` and `Template`.
- **Probed on git 2.47:**
  - `git add -A` exits 128 and adds nothing if the tree holds a nested repo with no commits. With `--ignore-errors` it exits 1 and adds the rest.
  - `git add` runs `filter.*.clean` commands from the repo's own config.
  - `checkout-index -f` silently deletes a directory, ignored files included, when it sits where a file should go.
- **HTTP servers have a 30 s `WriteTimeout`**, so undo and redo get a 25 s overall context.

## Package layout: `internal/turns`

```
runner.go    Runner, ExecRunner, hardened env and args
repo.go      toplevel, unsupported reasons, snapshot(), tree helpers
refs.go      ref names, metadata JSON, load, prune
state.go     pure: []record -> undoable/redoable/expired, next seq
activity.go  per-toplevel tracker
service.go   Service: Observe, List, Diff, Undo, Redo, AgentGone, Close
diff.go      TurnDiff parsing and caps
restore.go   drift check and restore
main_test.go testenv.Main (required for new packages)
```

```go
type Cmd struct { Dir string; Env []string; Stdin io.Reader; Args []string }
type Runner interface {
    Run(ctx context.Context, c Cmd) (stdout, stderr []byte, exit int, err error)
    Stream(ctx context.Context, c Cmd, read func(io.Reader) error) error
}
type AgentInfo struct { Workspace, Harness string; Enabled bool }
type Agents interface { Lookup(name string) (AgentInfo, bool, error) }
type Work struct { Cwd string; From, To time.Time } // To zero = still running
type Dispatches interface { Work() []Work }         // non-isolated only
type Event struct { Agent, Kind, Prompt, Key string }

func New(Options{Runner, Agents, Dispatches, Publisher, Now, Budget, Logf}) *Service
```

`turns` imports `observe`, `bgshell` and `config` at most, never `web` or `daemon`.

## Steps

Steps 1–6 are sequential. Step 7 is independent and can run in parallel. Each step is one commit, and each test is watched failing first. Tests use real git in `t.TempDir()`, with no sleeps.

### 1. Hardened runner and snapshot
Files: `runner.go`, `repo.go`, `main_test.go`

**First failing test:** `TestSnapshotLeavesUserIndexByteIdentical`. It covers untracked, deleted, renamed and chmod'd files, checks the tree contents, and compares index bytes before and after.

- **Env:** strip inherited `GIT_*`, then set `GIT_OPTIONAL_LOCKS=0`, `GIT_NO_LAZY_FETCH=1`, `GIT_TERMINAL_PROMPT=0`, `LC_ALL=C` and a fixed author/committer (`leo` / `bots@blackpaw.studio`).
- **Args on every call:** `core.fsmonitor=false`, `core.hooksPath=/dev/null` (`update-ref` fires `reference-transaction`), `core.splitIndex=false`.
- **Limits:** 5 s per command. Cancel with SIGTERM so git removes its lock files, with a 100 ms `WaitDelay`.
- **Filters:** read `git config --show-scope --get-regexp '^filter\.'`. Keep drivers from system or global scope (LFS). Blank those from local or worktree scope and record their names.
- **Toplevel:** `rev-parse --show-toplevel`, symlink-resolved. It must equal or contain the workspace, otherwise `not_git` (guards against a hostile `core.worktree`). No HEAD means `no_commits`.
- **Snapshot:**
  - Find the index with `rev-parse --git-path index`; a missing index is fine.
  - Copy it to a private temp dir **and preserve its mtime**. A newer mtime defeats git's racy-clean check and hides same-size edits.
  - Run `add -A --ignore-errors`, accepting exit 1 with a log line, then `write-tree` and `commit-tree -p HEAD`.

More tests:
- same-size edit immediately after `git add` is captured
- linked worktree
- workspace in a subdirectory
- nested repo with no commits
- a local filter command and a `reference-transaction` hook never run (sentinel file)
- unsupported reasons `not_git` and `no_commits`

Verify: `go test -race ./internal/turns/`

### 2. Refs, metadata and state rules
Files: `refs.go`, `state.go`

**First failing test:** `TestUndoRedoFlags`, a table over the pure function.

- **End commit message:** the spec's metadata JSON on one line, plus `root` (toplevel).
- **Base commit message:** `{v, seq, agent, started_at, prompt_preview, baseline, key, root, expired:[seq…]}`. This lets a running turn survive a daemon restart.
- **`expired`** lists the turns that were undone when this turn started. The spec's literal rule breaks here: undo N, start M, undo M would make N redoable again. `redoable` is therefore the lowest-seq undone turn that no later base lists as expired, with no non-undone turn newer than it.
- **Undoable:** the newest non-undone turn, only if it has both base and end. A running turn makes nothing undoable.
- **Load:** one `for-each-ref` using `%(contents:subject)`. Skip unparseable refs, but still count their seq.
- **Root mismatch:** hide turns whose `root` differs from the current toplevel. Worktrees of one repo share refs, so a deleted agent's name reused in another worktree would otherwise inherit its turns.
- **Prune:** `update-ref --stdin`, deleting every ref of seqs below the newest 10.
- Validate names with `config.IsAgentName` before building refs.

More tests: 12 turns leave 10; next seq after pruning; reused name in a second worktree sees no turns; undo N, start M, undo M gives M redoable and N not.

Verify: `go test -race ./internal/turns/`

### 3. Turn lifecycle and the shared flag
Files: `service.go`, `activity.go`

**First failing test:** `TestTurnRecordsBaseAndEnd`, driving `Observe` with submit, edit, stop.

`Observe(Event)` handles:

| Event | No open turn | Open turn |
|---|---|---|
| UserPromptSubmit | begin (synchronous) | harness injection, same key or no key: ignore. Different non-empty key: close the old turn, then begin |
| Stop / Interrupt / StopFailure | ignore | mark ended, take `end` in a goroutine |
| SessionEnd | clear activity | clear activity, leave the turn open |

- **Locking:** one context-aware semaphore per toplevel. Begin first waits for this agent's pending end, inside the budget.
- **Budget:** 2 s for wait plus snapshot, then a separate 500 ms context for the fallback commit and ref write.
- **Fallback base:** the previous turn's `end` tree. If the newest turns are undone, use the `base` tree of the lowest undone one, because that is what is on disk. With neither, don't record the turn.
- **Missing end:** a successful new base also becomes the old turn's `end`. Its outcome is `interrupted`, or the real outcome if the end hook arrived but its snapshot failed.
- **Restart recovery:** a newest seq with a base and no end is loaded as open, with its key, and marked `shared: true`.
- **Shared:**
  - Feed the tracker from every agent's hooks before the enabled and harness checks.
  - An agent starting or already working flags every open turn in that toplevel.
  - At end, also check `Dispatches.Work()` for overlapping intervals with the same toplevel (cache cwd → toplevel).
- **Events:** publish `agent_turns_changed` only after refs are written, at start and at end.
- **`Close(ctx)`** waits for pending ends. **`AgentGone(name)`** clears that agent's activity.

More tests:
- `previous_end` on a runner wrapper that blocks until its context ends, with a short injected budget
- fallback after an undo
- no previous turn means nothing recorded
- mid-turn submit and task-notification ignored
- lost end hook with a new key
- restart in mid-turn, using a second `Service` on the same repo
- shared for a second agent, a plain dispatch and an isolated dispatch
- the refs already exist when the publisher is called
- disabled and unsupported harnesses write no refs

Verify: `go test -race -count=3 ./internal/turns/`

### 4. List and diff
Files: `diff.go`, `service.go`

**First failing test:** `TestDiffReportsEveryStatus` (added, modified, deleted, renamed, type_changed, binary, mode-only).

- **List:** `{supported, reason?, root?, turns}`, with `turns` always an array. Full object ids. Cache counts by `(base, end)`, since both are immutable. A running turn reports zero counts.
- **Files:** `diff-tree -r -M --raw --numstat -z base end`.
- **Patches:** one streamed `diff-tree -p -M -U3 --full-index --no-color --no-ext-diff --no-textconv --src-prefix=a/ --dst-prefix=b/`. Split on lines starting `diff --git `, which can't occur inside a hunk. A type change emits two sections for one file; join them.
- **Caps:** cut at a line boundary at 1 MiB per file and 8 MiB in total. Past the total, files keep their metadata with an empty patch and `truncated: true`. Stop reading early rather than buffering.
- Running turn: `ErrRunning`. Unknown seq: `ErrNotFound`.

More tests: odd filenames (newline, quotes, non-ASCII), a file containing the text `diff --git`, both caps with injected small limits.

Verify: `go test -race ./internal/turns/`

### 5. Undo and redo
Files: `restore.go`, `service.go`

**First failing test:** `TestUndoRestoresFilesAndRedoReapplies`, checking content, modes, symlinks, pruned empty directories, unchanged HEAD and a byte-identical user index.

1. Take the lock, reload refs, check `undoable` or `redoable`.
2. Snapshot the worktree as a commit with **no ref yet**.
3. Collect drifted paths without touching any file:
   - `paths(N)` that differ between `end(N)` and the snapshot
   - index entries (`ls-files -s -z`) matching none of HEAD, `base(N)` or `end(N)`; unmerged entries always count
   - paths absent from the snapshot but present on disk (now ignored)
   - restore targets that are a directory holding anything outside the removal set
4. If there is drift, return it. The spec writes `preundo` and then deletes it; writing it only after the check looks the same from outside and can't leave a false "undone" after a crash.
5. Write `preundo`.
6. Remove paths absent from the target **before** checking files out, so file/directory swaps and case-only renames work. Remove through `os.Root` so a symlinked parent can't escape the toplevel. Then prune empty directories.
7. `read-tree` into a temp index, then `checkout-index -f -z --stdin` with the working directory at the toplevel.
8. Publish the event.

- **`.gitignore` changed in the turn:** a file that was ignored at turn start, such as `.env`, looks "added", and undo would delete it. Restore `.gitignore` files first, run the to-be-removed paths through `check-ignore --no-index --stdin -z`, and leave the ignored ones in place.
- **Gitlinks (mode 160000):** shown in diffs, excluded from drift and restore.
- **Blanked local filters:** if `check-attr filter` gives a path in `paths(N)` a blanked driver, the turn isn't undoable, because raw blobs would be written over filtered files.
- **Redo:** restores from `preundo`, then deletes that ref. A path already equal to `preundo` isn't drift; without this, redo after a partial undo would always be refused.
- **Failure midway:** `ErrPartial` with the paths still not at the target (all of `paths(N)` if that can't be computed). Keep `preundo` and publish.

More tests:
- undo three turns in order, then redo each
- drift from an edit, a staged change and an ignored file, asserting exact paths
- redo refused after a new turn
- the `.env` case and the ignored-files-in-directory case, both asserting nothing is lost
- partial failure through a runner wrapper that fails `checkout-index`, followed by a successful redo

Verify: `go test -race ./internal/turns/`

### 6. Daemon wiring and HTTP
**First failing test:** `TestTurnsRoutes` in `internal/web/handlers_turns_test.go`, a table of status, code and body with a fake service.

- **`internal/observe/event.go`:** `EventAgentTurnsChanged`, `AgentTurnsChangedPayload{Meta; Agent}`, `FeatureTurnSnapshots`. Update `internal/clienttools/testdata/wire/hello-provider.json`.
- **`internal/web/handlers_attention.go`:** parse `prompt_id` and pass it as a new `AgentTurn.PromptID`. Don't put it in `TurnID`: the session router compares that between submit and stop, and a drained steer's Stop carries a new id.
- **`internal/web/handlers_turns.go`:** `TurnsService` interface and four handler constructors taking `func() TurnsService`, following `SidebarLayoutGetHandler`. No service: 503.
- **`apiResponse`:** add `Paths []string` and `Reason string`, both `omitempty`.
- **`internal/web/web.go`** (near line 788): GETs with `requireOperator`, POSTs with `requireOperatorToken`.
- **`internal/web/turns_work.go`:** map `consults.RunRecords()` (in memory) to `[]turns.Work`. Skip `Isolation == "worktree"`. Use per-turn intervals where a record has turns, so an idle dispatch doesn't count.
- **`internal/daemon/handlers_turns.go`:** `WithTurns` option and socket twins on the same `/api/v1/agents/{name}/turns…` paths, following `handlers_presence.go`.
- **`internal/daemon/server.go`:**
  - `observeAgentTurn` calls the router first, then `turns.Observe`.
  - `AgentGone` forwards to the service.
  - `Shutdown` calls `turns.Close` with a 5 s limit after the web server stops.
- **`internal/service/process.go`** (near line 1103): build the service with an agentstore-backed `Agents` adapter.

| Case | Response |
|---|---|
| unknown agent or seq | 404 `not_found` |
| GET turns, unsupported | 200 `{supported: false, reason, turns: []}` |
| diff, undo or redo, unsupported | 422 `unsupported` + `reason` |
| diff of a running turn | 409 `running` |
| drift | 409 `drifted` + `paths` |
| wrong turn | 409 `not_undoable` / `not_redoable` |
| restore failed midway | 500 `partial` + `paths` |

More tests: agent token refused on all four routes; proxy SSO allowed on GET and refused on POST; socket and web return the same body; a submit through `/api/agent/hook` creates the base ref before the response returns.

Verify: `go test -race ./internal/web/ ./internal/daemon/ ./internal/observe/... ./internal/service/ ./internal/clienttools/`

### 7. Config (parallel)
**First failing test:** `TestResolveTurnSnapshots` (unset is true, defaults false, template overrides either way).

- `internal/config/config.go`: `TurnSnapshots *bool` on `Defaults` and `TemplateConfig`, and `ResolveTurnSnapshots(tmpl) bool` beside `ResolveIdleSuspend` (line 536).
- `internal/web/schema/registry.go`: a field in the defaults and template sections. `*bool` already maps to `KindTriBool`.
- Update the goldens in `internal/web/testdata/configapi/`.
- Add a shared-templates and follow-export round-trip test, including an explicit `false`.

Verify: `go test -race ./internal/config/ ./internal/web/... ./internal/follow/`

### 8. Docs
- New `docs/configuration/turn-snapshots.md` (routes, codes, refs, limits) and its `mkdocs.yml` entry
- `config-reference.md` defaults and template tables
- `CHANGELOG.md`, and the package list in `CLAUDE.md`

### 9. Integration gate
1. Review: `review.concurrency` on `git diff main...HEAD`, since this code can delete user files. Bar: P0/P1 plus anything a realistic workload can hit.
2. `heavy make test`, then `make lint`.
3. `make e2e`, only through `env -i … TMUX_TMPDIR=$(mktemp -d)`. Run from a dispatch pane without that, it kills the pane.
4. Live check on an isolated daemon (private `LEO_HOME` and `TMUX_TMPDIR`), never `leo service restart`:
   - two claude turns, then list, diff, undo, undo, redo over the socket
   - one Escape-interrupted turn followed by a new prompt
   - one background-task notification in mid-turn
   - time added to the submit hook on a large repo

## Risks

- **Large untracked files:** `add -A` writes them into the repo's object store every time they change, and a timed-out add can leave temporary objects until `git gc`. The off switch is `turn_snapshots: false`.
- **Slow repos:** those that can't snapshot in 2 s get `previous_end` baselines, which fold edits made between turns into the next turn.
- **Visible refs:** `git log --all` and graph clients will show `refs/leo/turns/*`. `git push --mirror` would publish them, with prompt previews and untracked file contents.
- **Drained steers:** claude can run a queued prompt as its own turn with no submit hook. Those edits belong to no turn and show up as drift.
- **Interrupted claude without the bridge:** it reads as working until its next prompt, so neighbours may show `shared: true` unnecessarily.
- **Web disabled:** hooks arrive only over the web listener, so no turns are recorded.
- **Older followers:** check how an older Leo treats an unknown `turn_snapshots` key in a shared templates file before setting it on a lead.

## Decisions to confirm

I recommend each of these, and the steps above assume them.

1. **Extra metadata:** `root` in the end commit, and JSON in the base commit. Both are additions to the spec's schema.
2. **Redo expiry** stored through `expired`, replacing the spec's literal `redoable` rule.
3. **Fallback after an undo** uses the undone turn's base rather than the previous end.
4. **Repo-local filter drivers** are blanked, and turns touching their paths can't be undone. The spec's hardening list doesn't mention filters. The alternative is running commands from the repo's config inside the daemon.
5. **Submodule and nested-repo pointers** appear in diffs but are never restored.
6. **Error fields:** `paths` and `reason` sit at the top level of the envelope next to `code`. I didn't read the leoterm spec, so please confirm this with the Mac side before step 6.
7. **Running turns** report zero for `files_changed`, `additions` and `deletions`.

## Orchestrator resolutions (2026-12-21)

- Decisions 1–5 and 7 accepted as written.
- Decision 6 overridden: error details go under `data`, as agreed with the Mac client: `409 {ok:false, code:"drifted", error, data:{paths:[…]}}`, `422 {…, code:"unsupported", data:{reason}}`, `500 {…, code:"partial", data:{paths}}`. Do not add top-level `paths`/`reason` to `apiResponse`.
