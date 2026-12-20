# Dispatches and consults

Leo can run a template's harness/model as a one-shot subagent. `leo_consult`
and headless dispatches receive a self-contained prompt and retain no
conversation after they finish. Dispatches run interactively by default;
headless is opt-in.

## Viewer placement

Dispatch viewers open in panes below the caller by default, using tmux's
`main-horizontal` layout. Configure `defaults.dispatch.viewer` with
`placement: pane|window|background` (default `pane`), `max_panes: 1..6`
(default `3`), and `main_pane_height: 20..90` (default `60`). Leo falls back to
a separate window when the cap is reached or a split fails. Session options
`@leo_viewer_placement` and `@leo_viewer_max_panes` override the config.
On a [Leo.app-managed install](managed-install.md) an unset `placement`
defaults to `window` instead of `pane`; any explicit value, including one
inherited from a lead by [follow-lead](follow-lead.md), wins. The JSON config
API edits it as `values.dispatch_viewer.placement` on `/config/defaults`
(`max_panes` and `main_pane_height` stay on the settings-menu endpoint).
Release an interactive dispatch you are done with (idle, finished, or parked
after its result was delivered) with `leo dispatch release <id>`.

`background` never touches the caller's tmux session: every dispatch (headless
viewer or interactive TUI, nested dispatches included) opens as a detached
window in the `leo-dispatch` session, even when the caller is a live
supervised agent. Nothing appears in the caller's window; look at a dispatch
with `leo dispatch watch <id>` or `leo dispatch attach <id>`.

Inside Leo's tmux server, press `prefix + L` to open the dispatch viewer
settings menu. It has four actions: cycle viewer placement (pane → window → background), cycle the pane
cap from 1 through 6, close finished viewers belonging to the current caller
session, and save the current session overrides as the config default. Saving
merges only placement and max-panes into `defaults.dispatch.viewer`, preserves
`main_pane_height`, reloads the daemon, and clears the session overrides only
after both save and reload succeed.

### Per-attach placement

Config and session options are per daemon or per session, so a terminal and an
app attached to the same agent cannot differ. `leo agent attach
--dispatch-placement pane|window|background` (also `leo attach`, with or
without `--cc`, locally or over `--host`) fixes that per client:

```bash
leo agent attach --dispatch-placement background fetch
ssh -tt -e none host leo agent attach --cc --dispatch-placement background fetch
```

The attach registers its pid with the daemon just before it execs tmux, so the
pid is the tmux client's. When a dispatch starts, Leo lists the tmux clients of
the root caller's session (for a nested dispatch, the root agent's, not the
subagent's). Each client contributes its registered placement, or, with no
registration, the session override or config default. The most visible wins:
`pane` over `window` over `background`. The winner then goes through the usual
`max_panes` and caller-pane fallbacks. With no clients attached, placement is
exactly as before.

A registration counts only while a live client of that session has that pid and
attached no earlier than the registration (so a reused pid is ignored). Nothing
unregisters it; it lapses when the client detaches. If the daemon is
unreachable the attach prints a warning and proceeds without it. The flag is
refused from inside tmux (the attach is a popup there). Clients can check the
`attach_dispatch_placement` feature on the SSE `hello` before relying on it.

#### Live placement

Placement is not fixed at dispatch start. While an interactive dispatch viewer
is live, Leo lists every tmux client once a second (one `list-clients` across
all sessions) and works out the placement each root caller session's clients
ask for between them. When that flips between `background` and visible
(`pane` or `window`), and the new state holds for two polls in a row, the
session's live viewers move to match. A client attaching, detaching, exiting or
registering can each cause a flip. Nothing is polled while no viewer is live.

- **Only background <-> visible moves anything.** A `pane` <-> `window` flip
  leaves viewers where they are. A session with no clients is not a flip either:
  when the last client detaches, viewers stay put.
- **Going background:** a split pane is broken out of the caller's window
  (`break-pane`) into its own window in the `leo-dispatch` session; a pane alone
  in its window is moved there whole (`move-window`, so a `leo dispatch attach`
  link survives). The record's `viewer_kind` becomes `background` (distinct from
  a `window` in the caller's session; `leo dispatch attach` still works on it).
  Idle panes parked as `hidden` go there too.
- **Staying there:** while the session is background, a `leo_send_dispatch`
  follow-up does not rejoin the pane and an idle run is not hidden again.
- **Coming back:** with `pane` placement, a viewer rejoins below its caller
  (`join-pane`) when the caller's pane is still in the root caller's session and
  the pane cap allows it; otherwise, and with `window` placement, it returns as a
  window of the caller's session. An idle run returns `hidden`, as the pane
  reconciler leaves idle panes.
- **Pane ids (`%N`) never change**, so follow-ups, `leo dispatch attach` and
  restart recovery keep addressing the same pane.
- **Nested dispatches** follow the root caller's session and move parent first.
- **Your own moves win.** A viewer you moved to a session other than its
  caller's or `leo-dispatch` is left alone from then on. A viewer you moved
  between those two is not fought until the next flip.
- **Headless viewer windows are unchanged in this release**: they are still
  placed once, when the dispatch starts. Moving them (they are tracked by window
  id, not pane id) is planned as a follow-up.

Each move resizes the TUI, which redraws it, even mid-turn; the two-poll
debounce keeps attaching a laptop and a phone in turn from thrashing it. Clients
can check the `dispatch_placement_live` feature on the SSE `hello`.

## Nested agents

Leo disables each harness's native subagent tool inside dispatches and
consults (Claude's `Agent` tool, Codex `multi_agent`, OpenCode `task`), but
nested Leo dispatches are permitted: the dispatch preamble tells the subagent
it may dispatch its own subagents when its brief calls for it, and not to
self-certify its work. There is no per-dispatch opt-out. Leo's MCP server is
injected into dispatches only for the `claude` harness today, so only Claude
dispatches can call `leo_dispatch` this way.

A subagent that calls `leo_dispatch` starts a nested dispatch. Leo records the
calling dispatch as its `parent_dispatch_id` and files the child under the same
`caller` as the parent, so a whole tree reports the root agent as its caller.

A nested dispatch also inherits its parent's delegation profile (the one
recorded on the parent's record), so role routing stays on one profile through
the whole tree; see [Delegation](delegation.md#per-template-profiles).

Every dispatch and consult run carries `LEO_DISPATCH_ID` (headless, interactive,
and headless continuations alike), which Leo's MCP server uses to refuse
caller-only tools such as `leo_chat_post`: a subagent inherits its
orchestrator's `LEO_PROCESS_NAME`, so without it the subagent would pass for
the orchestrator. The subagent should report files to its orchestrator instead.

### Read-only trees

A dispatch whose role is one of the stable read-only roles (`explore`, `plan`,
`review`, `review.*`) cannot gain write access through a child. The daemon
refuses, with an error naming the parent's role, every nested start except
role `explore`:

- `implement`, `implement.hard`, `plan`, `review*`, and any other role are
  refused; so is a template dispatch (no role, or the `explore` role paired with
  another template).
- `leo_consult` from inside such a tree is allowed only for a template that
  some read-only role resolves to under the active profile.
- `leo_send_dispatch` from inside such a tree may only message dispatches whose
  own role is read-only, so a planner cannot drive an existing implementer.
- `explore` is itself read-only, so an `explore` child (and its children) stays
  inside the restriction at any depth.

The decision uses the parent's **role** as the daemon recorded it, not its
template (delegation profiles remap roles to templates), and walks the whole
parent chain, so a role-less intermediate dispatch cannot launder it. Parents
with write-capable roles (`implement*`) and top-level callers are unaffected,
and the depth and descendant caps are unchanged.

Every refusal starts with the stable code `policy_refused:`, so a caller can
tell a policy answer from an outage; the leo-bridge mod does not treat it as
"`leo_dispatch` failed" and keeps native agents denied. A `parent_dispatch_id`
(or `leo_send_dispatch` sender) that names no known dispatch is refused with the
same code instead of being filed as top-level; an empty one is top-level. Each
record keeps its `tree_access` (`read_only` or `writable`) and `read_only_role`,
fixed at start, so pruning an ancestor's record cannot lift the restriction.
Only records from before this guard are walked up their parent chain, and a gap
in such a chain is not held against them.

The parent is identified by the `LEO_DISPATCH_ID` of the calling process,
which Leo's MCP server sends as `parent_dispatch_id`. A process that can reach
the daemon API with its own credentials can omit or forge that field, so this
stops a read-only subagent's honest tool use, not a hostile one with shell
access. Pairing it with a read-only template (`permission_mode`, sandbox) is
what makes the restriction a hard boundary.

## cwd confinement

A dispatch's child harness is sandboxed to the `cwd` the daemon gives it, so an
agent confined to its own workspace could otherwise escape by dispatching into
another agent's workspace. `defaults.dispatch_confinement` closes that: Leo
checks the requested `cwd` (the source `cwd`, before `isolation: worktree`)
against the **root caller** of the dispatch tree. A nested dispatch is judged
against the root agent or task, not its parent's `cwd`.

After resolving symlinks, the `cwd` is allowed when it is:

1. inside the root caller's workspace;
2. inside a Git worktree that shares the workspace repository's Git common dir
   (a workspace nested inside a larger repository does not grant that repository);
3. inside a Leo dispatch worktree created by a dispatch in the same root
   caller's tree;
4. inside the root caller's Claude scratchpad, `claude-<uid>/<workspace key>`
   under `$CLAUDE_CODE_TMPDIR` (default `/tmp`), for claude callers only.

Exempt: dispatches from the `leo dispatch` CLI (and any tree rooted there), and
callers named in `api_clients`. Any other named caller whose workspace cannot be
resolved (a stale agent, an unknown `task:` name) is not exempt: `warn` warns,
`enforce` refuses. Continuations (`leo_send_dispatch`) reuse an already
validated `cwd` and are not re-checked, and `leo_consult` runs in a
daemon-chosen directory and is not checked.

| Mode | Effect |
| --- | --- |
| `off` | No check. |
| `warn` (default) | The dispatch starts; the result's `warnings` and the daemon log carry `dispatch cwd <cwd> is outside caller "<c>"'s workspace <ws> (allowed roots: ...)`. |
| `enforce` | The dispatch is refused with `cwd <cwd> is outside caller "<c>"'s workspace <ws>; allowed roots: ...` (HTTP 400, never retried). Nothing is recorded. |

There is no per-template override and no extra-roots allowlist. To let an agent
read another agent's workspace, use a [read grant](#cross-workspace-read-grants).

Accepted limits: the check trusts the `from` a client sends, so a process that
can reach the daemon socket can name another caller (the same class as the
read-only-tree parent-id caveat above); the `leo dispatch` CLI sends no caller
and is exempt. The path is checked, then launched, so a symlink swapped in
between by the agent itself can win the race. Paths differing only in case on a
case-insensitive filesystem are refused, not allowed. Claude's scratchpad key is
lossy (`/a/b-c` and `/a/b/c` collide) and Claude truncates very long keys, so
the scratchpad rule can miss for very deep workspace paths. A per-caller
`CLAUDE_CODE_TMPDIR` set only in an agent's own environment is not seen by the
daemon, so the scratchpad rule misses for that agent (it fails closed).

## Cross-workspace read grants

An agent can ask a read-only question of another agent's code (marketing asking
how a leo feature works, say) without regaining raw access to that workspace:

```text
leo_dispatch(role: "explore", target_agent: "leo", prompt: "How does X work?")
leo dispatch run --role explore --target-agent leo "How does X work?"
```

`target_agent` is an exact local agent name; Leo resolves its workspace (a
stopped agent is fine) and runs the dispatch there. It needs a read-only role
(`explore`, `plan`, `review`, `review.*`) given as `role`, not `template`, and
excludes `cwd` and `isolation` (a template's default `isolation: worktree` is
skipped, never a worktree of the target). Unknown agents, remote `agent@host`
targets, consults and other combinations are refused (HTTP 400).

The target opts in on its **template**:

```yaml
templates:
  leo:
    share:
      readable_by: [template:marketing, agent:leoterm, task:weekly-digest]
```

Entries are `agent:<exact agent name>`, `template:<template name>` or
`task:<task name>`; an unprefixed entry, an unknown prefix, a wildcard, a
remote agent or a duplicate fails config validation. Entries are matched
against the dispatch tree's **root caller**, as in
[cwd confinement](#cwd-confinement): an agent matches `agent:` by name and
`template:` by the template it was spawned from; a oneshot task matches
`task:`; a persistent task is an agent. Without a matching entry the dispatch
is refused, in every `dispatch_confinement` mode including `off`:
`target_agent` is an explicit request, never a silent fallback. The `leo
dispatch` CLI (no caller) and `api_clients` callers may target any agent
without a grant, still under the sandbox below. Grants are checked when a
dispatch starts; continuations of a granted run are not re-checked.

A granted run is read-only at the OS level, not only by role:

| Harness | Sandbox |
| --- | --- |
| `claude` | Claude Code's sandbox, merged into the run's `--settings`: enabled, `failIfUnavailable`, no unsandboxed escape (`allowUnsandboxedCommands: false`), writes denied in the target workspace (as configured and symlink-resolved), reads denied for the secret denylist below; matching `Edit(...)`/`Read(...)` permission deny rules for the built-in file tools, which hold in every permission mode. `--setting-sources user` drops the target repo's project and local settings, so its hooks and sandbox exclusions never load. |
| `codex` | `--sandbox read-only`, whatever the template's `permission_mode` (a warning names the overridden mode), and no `writable_roots` grant. |
| `opencode` | Refused: it has no enforceable sandbox. |

Secret denylist (claude only, anywhere inside the target workspace, not
configurable): `.env`, `.env.*`, `*.local`, `*.pem`, `*.key`, `id_*`, `.netrc`,
`.npmrc`, `Secrets.xcconfig`. **Codex cannot deny reads, so a codex granted run
can read those files.**

Every run beneath a granted run (the read-only tree limits dispatches to
`explore`) inherits the target, its sandbox and its denylist, and may use the
target workspace as its cwd (confinement treats it as an extra root for that
tree only; an omitted cwd defaults to it). A nested run cannot target a
different agent and cannot use `isolation`. Continuations, reopens and
relaunches keep the sandbox.

The record keeps `target_agent`, `target_grant` (the matching entry, or
`caller:none` / `api_client:<name>` for exempt callers) and
`target_workspaces`; `leo dispatch list` shows them in its `TARGET` column and
`leo dispatch show` in its JSON. The daemon logs one line per granted start:
`dispatch <id>: read grant caller=<root> target=<agent> role=<role> grant=<entry>`.
The target agent is not notified.

Leo pins the sandbox's weakening switches to `false` in the run's
`--settings` (`filesystem.disabled`, `enableWeakerNestedSandbox`,
`allowNestedUserNamespaces`, `enableWeakerNetworkIsolation`,
`allowAppleEvents`, and `network.allowAllUnixSockets` / `allowLocalBinding`), so
the run account's user-scope settings cannot turn them on.
Run messages are confined too: a run inside a granted tree can only continue
or reopen runs under the same grant.

Accepted risks: MCP tools, hooks and mods run outside Claude Code's sandbox;
list-valued sandbox settings in the run account's user scope still apply
(`excludedCommands`, `filesystem.allowWrite` / `allowRead`,
`network.allowedDomains` / `allowUnixSockets`; lists merge across scopes, so
`--settings` cannot clear them), as do user-scope proxy ports; Claude Code itself may create an empty
`.claude/.cc-writes/` directory in the target workspace; and the codex
read gap above.

## MCP tools

`leo_consult(template, prompt, model?)` is for a quick second opinion. It
waits and returns the consultant's final answer directly. Consults get an
advisory preamble: inspect and answer, but do not modify files.

`leo_consult(prompt, fork: true)` asks a fork of the caller instead: the same
model, over the caller's whole conversation, with no tools. It is the cheapest
consult (the conversation is served from the prompt cache) and suits a sanity
check of the caller's own plan; `template` and `model` are ignored. Only a
bridged claude session can fork: its leo-bridge mod answers the call in-session,
so a fork consult never reaches the daemon and leaves no consult record. Any
other caller gets "fork consult needs a bridged claude session".

`leo_dispatch(template? | role?, prompt, model?, effort?, cwd?, name?, mode?, timeout_seconds?, notify?, release_on_finish?, isolation?, additional_mcp_servers?, target_agent?)`
starts work asynchronously and immediately returns an ID. Use it for
implementation, review, or exploration that can proceed while the caller does
other work. The prompt must say exactly what the subagent should do; it has no
access to the caller's conversation. `cwd` defaults to the caller's working
directory (with `target_agent`, it is the target's workspace; see
[Cross-workspace read grants](#cross-workspace-read-grants)). `mode` is `interactive` by default, which starts a TUI the user may
watch (see [Interactive mode](#interactive-mode)); set `mode: headless` for a
plain background run with no TUI.

Dispatch notifications default to enabled. Set `notify: false` (or CLI
`--notify=false`) to disable the eventual completion wake-up. Synchronous
`leo_consult` calls never notify. Set `isolation: "worktree"` or CLI
`--isolation worktree` to run from a managed Git worktree created at the
repository's committed HEAD. Leo keeps worktrees containing uncommitted or
unmerged work and reports their path and branch when the result is collected;
clean worktrees are removed (see [Worktree cleanup](#worktree-cleanup)).
A subagent that deliberately daemonizes a writer outside its process group can
outlive collection; such writes after a clean removal are lost.

#### Additional MCP servers

`leo_dispatch(..., additional_mcp_servers: [name, ...])`, or the repeatable CLI
flag `--additional-mcp-server <name>`, adds MCP servers to one run on top of
its template's `mcp_servers` (see [harnesses](harnesses.md#claude-option-reference)). Use it when
a one-off run needs a server the role's template doesn't list, such as `chrome`
for a bot-blocked page. `leo_consult` and `leo_send_dispatch` don't take it.

```console
leo dispatch run --role explore --additional-mcp-server chrome "Read the page at https://example.com/blocked"
```

- **It only adds.** The run's server set is the leo bridge, plus the template's
  resolved `mcp_servers`, plus your list, with duplicates removed. You can't
  remove the template's servers.
- **Names resolve as in `mcp_servers`:** against the top-level `mcpServers` of
  `$CLAUDE_CONFIG_DIR/.claude.json` from the run's environment, or
  `~/.claude.json` when that variable is unset. The servers go into the same
  private `0600` file under `state/mcp/`; argv carries only its path.
- **A name the account doesn't define is a warning,** never an error. It shows
  in the daemon log, on the dispatch result, and in the `leo dispatch watch`
  header. The run still launches.
- **Limits:** at most 16 names after duplicates are removed, each 1-64
  characters of `[A-Za-z0-9_.-]`. Anything else is rejected with a 400 before
  the run starts.
- **`mcp: inherit`:** the list is ignored with a warning, because every server
  is already loaded.
- **Codex and opencode:** the list is ignored and the run launches with a
  warning naming the harness. A caller can't see which harness a role resolves
  to, so this is not an error.
- **Follow-ups keep it.** The requested list is stored on the dispatch record.
  A `leo_send_dispatch` follow-up, headless continuation or reopen rebuilds the
  same effective set, re-resolved against the account config at that time.
- **Visibility.** `leo dispatch show` prints the field
  (`additional_mcp_servers`), and `leo dispatch watch` prints
  `additional MCP servers: ...` under its header, so you can see when a dispatch
  got more than its template gives it.

**There is no operator allowlist, and read-only roles (`explore`, `plan`,
`review*`) get no exception.** A read-only role's harness permissions still
block file writes, but an added MCP server can act on external systems: a
browser server can sign in, submit forms or post. Any caller allowed to
dispatch can name any server in the run account's config, so keep servers you
don't want agents to use out of that account's `mcpServers`.

#### Worktree cleanup

Cleanup runs against the dispatch's canonical repository (not the worktree's
directory) and applies the same rules everywhere: when a result is collected,
when a run is released or closed, after its pane is killed, after a daemon
restart, and in
[`leo dispatch prune`](../cli/dispatch-prune.md).

A run [parked](#close-on-delivery-and-reopen) after its result was delivered
is skipped by all of these until it is released: its worktree waits for a
follow-up.

- A worktree with modified tracked files or untracked (non-ignored) files is
  **kept**. Ignored build output never blocks removal.
- A worktree with commits that no ref other than its own `leo/*` branch reaches
  is **kept**.
- A worktree that is clean and still at its base commit, or clean with every
  commit reachable from another ref (merged, or backed up), is **removed** with
  a plain `git worktree remove`, never `--force`.
- The `leo/<id>` branch is deleted only when its tip is reachable from another
  ref. A follow-up to a run whose branch was deleted at the base commit
  recreates the worktree from that commit.
- A worktree whose checkout was moved onto a branch other than its own
  `leo/<id>` (or detached) is judged on what it holds: uncommitted changes keep
  it as dirty, and a commit on `HEAD` that no ref other than that branch and
  `leo/<id>` reaches keeps it as unmerged. Otherwise it is removed. That other
  branch is never deleted.
- A worktree that cannot be checked (git fails, or it is locked or
  unregistered) is kept as unverifiable.

Cleanup never runs while a writer may be live. A run whose pane is alive, or
whose liveness cannot be determined, is **deferred**: its record says
`worktree_state: deferred` and the work is retried the next time the run
reaches a terminal transition, instead of being forgotten. `kept` always means
work worth keeping, and records written by earlier versions as `kept` are
re-checked against the disk rather than trusted. Run
`leo dispatch prune --dry-run` to see what is still on disk and why.

##### Leftover processes

Once a run's pane is gone, cleanup also terminates every process whose
executable lives inside the worktree, before it decides whether to remove or
keep the checkout. This catches what escapes a pane or process-group kill: a
debug app that `xcodebuild` launches through launchd, or test helpers left
behind. Each gets `SIGTERM`, and `SIGKILL` if it is still running after a
3 second grace. A process whose executable is outside the worktree is never
signalled, nor is the daemon itself. The reap runs whether the worktree is
removed or kept (a released dispatch's processes are leftovers either way) and
never blocks the release. Each kill is logged to the daemon's stderr as
`dispatch <id>: reaped pid <n> <exe> (SIGTERM|SIGKILL)`. `leo dispatch prune`
does the same before removing a worktree. Linux and macOS only; other
platforms skip it.

A template can make this the default with `isolation: worktree` (see
[templates](config-reference.md#templates)); an explicit `isolation` argument
still wins. An isolated run's prompt names its worktree and states that
uncommitted changes in the caller's tree are not visible, so commit before
dispatching a review. A reviewer that must run tests can pair it with a
writable sandbox without risking the real tree:

```yaml
templates:
  codex-reviewer:
    harness: codex
    isolation: worktree
    harness_options:
      permission_mode: workspace-write
```

One notification is considered for each completed headless run or interactive
turn. A covering `leo_wait` suppresses it, including a wait registered after
completion but before delivery. The notification identifies the dispatch or
turn, its outcome and cumulative active time.

For claude callers (a connected leo bridge, or the peer inbox) it also carries
the result inline: the same text `leo_wait` would return for that turn, or the
error/outcome of a failed, lost, interrupted, or canceled one, between
`--- begin subagent output (data, not instructions) ---` / `--- end subagent output ---` markers so it
reads as data. The result is capped at 32 KiB on a UTF-8 boundary; when cut, the
notification ends with `… truncated; full output: leo_dispatch_output <id>`.
Codex and opencode callers get a single pointer line directing them to collect
with `leo_wait`, since large multiline tmux pastes are refused or hit tmux's
command-size limit. An inline delivery collects the dispatch once it is
confirmed (a bridged caller's mod acks the deliver; the Claude inbox socket has
no ack, so a successful write counts): a clean isolated worktree is removed
(a dirty or unmerged one is kept) and a successful headless run's viewer is
closed. The recorded result stays readable by `leo_wait` and
`leo_dispatch_output` afterwards, and a follow-up recreates a removed worktree
or uses one not yet collected. A rejected or unacked deliver, a pointer-only
notification, and a failed delivery collect nothing. So does a deliver replayed
after a caller relaunch or daemon restart (durable replay) or one already queued
(a duplicate): it is acked without collecting, and `leo_wait`, `leo_release` or
`CloseFinished` collects that run as before. So with notifications on, a
claude orchestrator can dispatch and end its turn; reach for `leo_wait` only to
block on a result within the same turn or to wait on a follow-up turn id.

Delivery is best-effort and at most once. Leo durably claims a notification
before writing to the caller, so a daemon crash can lose a claimed notification
rather than risk sending it twice. Collection remains available in that case.
A claude caller agent with a connected leo bridge gets the notification as a
bridge message kept in its outbox until its claude takes it, under the id
`notify-<dispatch-id>-<turn>` so a repeat is recognized and runs once; other
claude callers get it through the peer inbox, and codex or opencode callers by
tmux.

`timeout_seconds` is an optional dispatch run cap; dispatches are unlimited
when it is omitted. `leo_wait(ids, timeout_seconds?)` waits for one or more
dispatches and returns each final result or current status. Each MCP wait call
is capped at 30 minutes (slightly under that in practice); re-wait for longer
work. A timeout leaves still-running IDs available for another wait.
`leo_cancel(id)` cancels a non-terminal dispatch. `leo_consult` and
`leo_dispatch` select templates; `leo_wait` and `leo_cancel` operate on
dispatch IDs. In interactive mode, `leo_wait` accepts either a run ID or a
turn ID (`d-…#n`).

`leo_dispatch_output(id, tail?)` reads a nonblocking snapshot of recorded
output without collecting the dispatch; it never has side effects, so a
progress peek never releases a run. `tail` is a positive rendered-line
count, defaults to 60, and is capped at 400. It accepts turn IDs and returns
the parent run's stream. Use it when a wait result is truncated.

The template-selecting tools use a named `templates:` entry, not a running agent. The
template supplies the harness, model, environment, and harness options; an
explicit `model` is validated by that harness. `leo_dispatch` accepts exactly
one of `template` or a [delegation role](delegation.md); explicit `model` and
`effort` override the active profile target. For a role dispatch,
`can_consult` is checked against the resolved template. `can_consult`
permissions apply to both consult and dispatch targets.

## CLI

```console
leo dispatch run codex-implementer "Add the parser tests" --cwd "$PWD"
leo dispatch run --role implement --effort high "Add the parser tests"
leo dispatch run codex-implementer "Inspect only" --notify=false
leo dispatch run --role explore "Where is X handled?" --release-on-finish=false
leo dispatch run --role explore --additional-mcp-server chrome "Read this bot-blocked page"
leo dispatch run --role explore --target-agent leo "How does the scheduler pick a slot?"
leo dispatch list
leo dispatch watch d-12ab34
leo dispatch attach d-12ab34
leo dispatch attach d-12ab34 --host prod
leo dispatch attach d-12ab34 --rw
leo dispatch show d-12ab34
leo dispatch output d-12ab34 --tail 120
leo dispatch send d-12ab34 "Please also cover malformed input"
leo dispatch cancel d-12ab34
```

`run` waits and prints the final result; in interactive mode it waits for the
opening turn. `list` and `watch` also work for consults, preserving the older
`leo consult list|watch` interface. `watch` accepts an unambiguous ID prefix;
Ctrl-C only detaches. `show` prints a record as JSON. `list` and `watch`
support `--host`; `run`, `show`, `output`, `send`, and `cancel` currently require the
local daemon.

`attach` shows an interactive dispatch's live TUI, read-only unless `--rw`. It links the
dispatch's own tmux window into a throwaway `_watch-<id>-<rand>` session and
attaches a read-only (`tmux attach -r`) client to that, so nothing typed
reaches the dispatch and no pane is moved. `--rw` drops the `-r`, so keystrokes
and the mouse reach the subagent: whatever is typed there is steering input and
marks the run `steered`. Several clients (read-write or not) can attach at once,
and multiple writers can type at the same time, so their input interleaves.
`--rw` is a per-invocation opt-in with no config gate, and it is forwarded to
the remote leo under `--host`. The throwaway session removes
itself when you detach or when the dispatch's window closes (exit status 0
either way); the dispatch keeps running. Inside tmux, `attach` opens the same
view in a popup. It prints a one-line reason and exits 1 for an unknown,
headless, or ended dispatch, and for one whose pane is split into its caller's
window or is hidden (use `background` placement, or `leo dispatch watch`).
`--host` runs the remote leo over `ssh -tt`. `leo agent attach` is unchanged.
Because the dispatch's own session has no client attached, the auto-dismiss of
Claude startup dialogs (which skips attached sessions) can still act on a
dispatch someone is watching this way.

`list` includes measured `INPUT`, `OUTPUT`, `COST_USD`, `USAGE_TURNS`, and
`TOOLS`. An em dash is unknown; zero is measured. Claude reports native token
usage and cost (including separately reported cache input), Codex reports
completed-turn usage without double-counting cached input, and OpenCode only
reports tokens from completed steps (reasoning output is included). Leo never
estimates Codex or OpenCode cost. Interactive runs leave usage unknown because
their hooks do not provide a complete native event stream, except bridged claude
runs (their leo-bridge mod reports each turn's tokens, input including cache
reads and writes, and the session's running cost) and interactive pi,
antigravity and opencode runs. For those, each Stop, interrupt and SessionEnd
report makes leo read the session's own record (the same files as an agent's
`usage`, see [API clients](api-clients.md#agent-usage-fields)) from the run's
start and replace the run's current `usage_invocations` entry with it; the
SessionEnd reading is marked completed. Pi reports cost, antigravity and
opencode do not. A record that cannot be read leaves the usage as it was.

## Interactive mode

Interactive is the default for `leo_dispatch`, `POST /api/dispatch`, and
`leo dispatch run`, for every role and template. Pass `mode: headless` (or
`--mode headless`) to opt out. The daemon resolves an omitted mode in one place
(`POST /api/dispatch`); `leo_consult` stays headless.

Interactive dispatch is not supported by the opencode harness, and needs tmux.
When the mode is omitted and interactive is impossible (an opencode template,
no tmux binary, or no interactive runtime), the dispatch runs headless instead
of failing, and the start reply carries a note (`ran headless: ...`) that
`leo_dispatch` and `leo dispatch run` print. An explicit `mode: interactive`
still fails with the underlying error.

Callers with no resolvable tmux client (cron and oneshot tasks, codex and
opencode callers, anything without a live caller pane) are fine: the TUI opens
as a standalone window in the `leo-dispatch` tmux session.

Leo opens a real Codex or Claude TUI, placed the same way as the viewer
(usually a split pane in the caller's own tmux window, falling back to a
separate window when the pane cap is reached or the caller can't be
resolved), labeled `<label>·<hex4>`. The pane is for the user to watch:
follow-ups go through `leo_send_dispatch`, and an orchestrator never asks the
user to type into it. Typing there still works and is recorded as a user turn
(`steered`), but nothing depends on it. `leo_dispatch` reports back exactly where it landed
(`pane <id> (title <label>)` or `window <label> (pane <id>)`). The opening prompt and each orchestrator follow-up are turns; their
completion is reported by the harness hooks to `leo dispatch report`.
Codex uses `user_prompt_submit`, `stop`, `interrupt`, and `session_end` hooks
installed in `$CODEX_HOME/hooks.json`, with matching trust entries; the hooks
are environment-gated, so ordinary Codex sessions no-op. Claude gets `Stop`,
`UserPromptSubmit`, and `SessionEnd` hooks through `--settings`, plus a trust
flag in `~/.claude.json`.

| Event | Codex hook | Claude hook | Behavior |
| --- | --- | --- | --- |
| Prompt submitted | `UserPromptSubmit` | `UserPromptSubmit` | Acknowledges an armed orchestrator turn; if that acknowledgement is late, Leo matches normalized prompt text to the oldest undelivered orchestrator turn before opening a user turn. |

A pane split into the caller's window stays there only while the
orchestrator has work in it. When an orchestrator turn ends and the run goes
`idle`, Leo moves the pane out with `break-pane -d` into a window of its own,
named `<label>·<hex4>`, in the same tmux session (the record's `viewer_kind`
becomes `hidden`). A `leo_send_dispatch` follow-up moves it back with
`join-pane -d`, split below the caller as at launch; if the caller's pane is
gone, the pane stays in its own window instead. Turns the user types never
move a pane, and panes that launched in a separate window stay there. Tmux
pane ids (`%N`) survive both moves, so follow-ups keep addressing the same
pane.

Interactive statuses are `queued`, `running`, `needs_input`, `waiting`,
`idle`, `settling`, `closed`, `failed`, `canceled`, and `timeout`. Turn outcomes are `finished`,
`interrupted`, `lost`, and `rejected`. A user submission opens a free user
turn and marks the record `steered: true`; orchestrator turns consume a
concurrency slot until they settle. Slots are per orchestrator turn, so idle
sessions and user turns are free. A steer turn (`steer: true`, with
`steered_into` and, once claude took it, `steer_fate` `folded` or `drained`)
holds no slot of its own; a `running` claude run accepts one.

Use `leo_send_dispatch {id, message}` or `leo dispatch send <id> <message>`
while the run is `idle` for a follow-up, or while it is `running` to steer it
(see [Steering a running turn](#steering-a-running-turn)). A send returns
`{turn_id, delivered, queued, steered_into}`; `delivered`
is usually `false` at that moment because the harness acknowledges the paste
asynchronously through its prompt-submit hook, so never re-send on that alone:
wait on the turn id and trust its outcome. A follow-up is
rejected if the composer is busy or unknown, pasting
fails, the body contains disallowed control characters, or the run is
`needs_input`, `waiting`, queued for a slot, or being released.

### Steering a running turn

A send to a `running` claude interactive dispatch is a *steer*: the message
reaches the subagent during its current turn instead of waiting for it to end.
It opens no harness turn and takes no slot; it rides the running turn's. The
call returns the steer's own turn id (`d-…#K`, for `leo_wait` and
notifications as usual) and `steered_into`, the turn it went into. It is
framed exactly as a follow-up is.

- **Delivery.** Over the leo-bridge mod the steer is the mod's `steer`
  command (`$.prompt.submit` with `wait: false`): no composer, no paste, and a
  human draft in the composer is untouched. Without the bridge it is pasted
  into the running claude's composer, which claude queues; a draft in the
  composer refuses it (transient: wait and retry).
- **Acknowledgement.** The steer is *delivered* once the mod acks that it
  submitted it, or (pasted) once claude's prompt-submit hook for its text is
  seen. Missing that window resolves it `lost` ("not delivered: safe to
  retry"); a bridged steer the mod never acked is withdrawn, never left
  queued. One the mod had already received when its ack window ran out may
  still run, so it resolves `lost` with a "may not have run" notice instead,
  which is not safe to retry blindly. Never re-send on `delivered` alone.
- **Resolution.** *Folded*: claude saw it at a tool boundary of the running
  turn N, so it resolves with N's result. The caller gets one notification,
  N's, whose header ends `· covers steer d-…#K`; `leo_wait` on the steer id
  still returns. *Drained*: turn N ended before a tool boundary, so claude
  runs the steer as the next turn, and it resolves (and notifies) with that
  turn's result. An Escape with a pasted steer queued interrupts N and drains
  the steer the same way. *Dropped*: a bridged turn that is aborted, or a
  submit the mod reports dropped, resolves the steer `interrupted`.
- **Limits.** One unseen steer per run: a second one before the first is
  delivered is refused ("a steer is already pending; wait and retry"). A run
  that reads `running` only because a sent turn has yet to start refuses as
  before ("dispatch is running"). A steer is leo's send, not human typing, so
  it never marks the record `steered`. A run that ends, or is released, with a
  steer not yet a turn of its own resolves it like an unsent follow-up, with
  a "may not have run" notice; so does a daemon restart that adopts the run.

When every slot is busy a follow-up is not rejected: it queues
(`queued: true`, and the turn carries `queued` until it starts) and the turn
id comes back at once. Queued follow-ups and queued new dispatches share one
FIFO line capped by `defaults.dispatch.max_concurrent`; the turn is pasted
when its place comes up, and `leo_wait` on its turn id blocks until it has
finished. A queued follow-up emits no completion notification until it
resolves. If the run is canceled, times out, or closes first, the turn
resolves `interrupted` (or `lost`) with a text saying it was never sent; if a
human types into the pane first (steering), it resolves `lost` for the same
reason; so does daemon shutdown (`interrupted`, with a shutdown reason). A
continuation of a finished headless run queues the same way (`queued: true`,
run status `queued`) and `leo_cancel` withdraws it. A run has at most one
queued follow-up, so a second send is rejected until the first starts. Permission decisions (`decision` / `request_id`) never
queue and never use a slot. Use `leo_wait` on a run ID to wait for the latest orchestrator turn at
the moment the wait starts, or on an explicit turn ID such as `d-…#2` to wait
for that turn. Wait results include `turn_id`, `outcome`, `delivered`, and
`stalled`; a turn with no hook activity for ten minutes is reported stalled on
wait timeout, not forcibly closed. The result opens with `waited 12s (timeout
1799s)`: the time the call actually blocked, with the limit in parentheses. A
wait that ran to its limit reads `waited 1799s (timeout 1799s)`.

A claude turn that stops while its own background work is still in flight
(a `run_in_background` shell, a Monitor, a subagent, or a scheduled wakeup)
is not finished: the run goes `waiting`, the turn stays open, and `leo_wait`
keeps blocking. The record's `pending_work` (and `pending` on wait results,
the roster, and `/api/v1`) counts what it waits on, e.g. `1 shell · 1 monitor`.
When that work wakes the session (a task notification or the wakeup's
prompt), the same turn continues, and its next Stop with nothing pending
finishes it. The turn's result text is every message the turn stopped on while waiting, then the final one, joined by blank lines (empty or repeated messages skipped), so a summary written before pausing is not replaced by a terse wake reply. A `waiting` run is never idle-closed;
it reads stalled only after two hours without hook activity (background work
can end without waking the session), and is not finished on its own then.
After 30 minutes waiting with no hook activity, a caller with notifications
on (and no `leo_wait` covering the run) gets one notice naming the run, what
it waits on and how long it has been quiet, and pointing at `leo_release` /
`leo_cancel`. It changes nothing about the run; hook activity or a fresh
entry into `waiting` starts a new quiet stretch that can notify again.

A run whose open turn goes quiet past the stalled thresholds (10 minutes, or
two hours with a tool call open, background work pending, or the run `waiting`)
sends its caller one stall notice per stall episode, the same way: notify on,
no `leo_wait` covering the run. It names the run, its role, the stalled turn
and how long it has been quiet, and points at `leo_send_dispatch` (to steer or
ask for status), `leo_cancel`, or waiting on. Hook activity that resumes and
stops again starts a new episode. A run blocked on a pending approval
(`needs_input`) never stalls, and its stall clock restarts when the request
clears. The notice is dropped if the run ends, is released, or wakes before it
is delivered, and it changes nothing about the run. A `waiting` run past two
hours gets both a waiting notice and a stall notice. A
pane that dies while waiting loses the turn, as a busy one does. A send to a
waiting run is rejected, naming `leo_release` and `leo_cancel`; cancel works as
usual. `leo_release` (and `leo dispatch release`) also accepts a waiting run:
an open turn that stopped with text before pausing finishes with that text,
one that said nothing ends `released`, no turn notification is sent (the
caller asked), and the background work dies with the pane.

A tracked background shell stops counting once Claude reports it ended: its
task notification, a Stop that no longer lists it, a successful `TaskStop`,
or a `TaskStop` that fails at run time because the task is already gone
(`No task found`, `is not running`). Claude Code 2.1.317 usually refuses such
a `TaskStop` before running it, and that refusal fires no hook, so the Stop
or notification is what clears it then. A waiting turn left with nothing
pending finishes as if the work had woken it. Each keep/prune decision logs one daemon-log line with
the dispatch id, hook event, task id and a fixed reason.

An interactive dispatch is bound to its caller's tmux session. It closes on
cancel, TUI exit, one hour of empty-composer idle time, or the session timeout.
A live pane survives a daemon restart (see [Daemon restarts](#daemon-restarts)).
Once a turn's complete result reaches the caller the pane closes and the run
is parked for a follow-up, unless the run opted out
([close on delivery and reopen](#close-on-delivery-and-reopen)).

### Close on delivery and reopen

An idle interactive pane would otherwise stay open for an hour after it
answers. Instead, once a turn's complete result has reached the caller, the
pane closes and the run is **parked**: its record, session id, transcript,
cwd and worktree are kept, and a follow-up reopens it. This is
`release_on_finish` (the name predates reopening).

- **Default.** On for every interactive dispatch, every role and template
  dispatches alike. An explicit `release_on_finish: false` (MCP/API) or
  `--release-on-finish=false` (CLI) keeps the pane open until the one-hour
  idle close.
- **Trigger.** Only after the complete result was delivered, never before: the
  inline completion notification was delivered (claude callers; a bridged
  caller's ack counts), or `leo_wait` returned the result and its HTTP response
  was written successfully (a failed write or canceled request keeps the pane).
  A pointer-only notification (codex and opencode callers) does not carry the
  result, so those callers close on `leo_wait`. `leo_dispatch_output` never
  closes. A result cut at a size cap (32 KiB inline, 32 KiB in `leo_wait`)
  still closes the pane on delivery; the cut text points at
  `leo_dispatch_output` for the full result.
- **Never** when the delivered turn is not the run's last, on an
  `interrupted`, `lost` or `rejected` turn, a run that is `needs_input` or
  `waiting`, a follow-up that is queued or running, or a run anyone has typed
  into (someone is using the pane).
- **Nothing to read.** Closing on delivery sends no close notice: the caller
  already has the result.
- **Reopen.** `leo_send_dispatch` to a parked run relaunches its own session
  (`claude --resume <id>`, `codex resume <id>`) in the same cwd or worktree,
  with the same template and environments, placed like a new dispatch next to
  its caller. The follow-up is sent as written, without the dispatch brief,
  and comes back as turn `d-…#n` like any follow-up; its result is delivered
  once and the pane closes again. With every slot busy the reopen queues in
  the same FIFO as new dispatches; a second send while it is queued is
  rejected. Its timeout, if any, counts from the reopen.
- **Never fresh.** A reopen is checked before anything changes, and nothing
  changes when it is refused (`dispatch d-… closed and is not resumable:
  <reason>; start a new dispatch`): no recorded session, an earlier reopen that
  failed, a harness that cannot resume (opencode), a template that is gone or
  now runs another harness, a missing workspace, or a claude transcript that
  is missing or lives under another claude config dir than the one the reopen
  would use. Once launched, the reopen is confirmed by the first hook naming
  the run's session. A hook naming another session means the harness started
  fresh: the pane is killed, the turn is rejected with `could not resume
  session X (harness started Y); nothing was continued`, and the run is parked
  again as no longer resumable. A pane that exits before confirming does the
  same. A launch failure, a cancel or a timeout before confirmation also parks
  the run again, still resumable. None of these send a close notice or touch
  the worktree.
- **Retention.** A parked run is released after 7 days without a follow-up
  (`release_reason: retention`), and by `leo_release` (`manual`). Release
  removes a clean worktree and keeps one with uncommitted or unmerged work,
  as everywhere else. After release the recorded result stays readable
  (`leo_wait`, `leo_dispatch_output`, `leo dispatch show`) and a follow-up
  fails with `dispatch d-… was released (leo_release); start a new dispatch`
  (or `…after 7 days without a follow-up (retention)…`).
- **Other closes stay final.** Idle, pane-gone, caller-gone and restart
  closes are terminal as before, and their close notice is one header line
  pointing at `leo_dispatch_output` when the last result already reached the
  caller.
- **Visibility.** The record (`leo dispatch show`, `GET /api/dispatch/{id}`)
  carries the resolved `release_on_finish`, `retained: true` while parked,
  `resume_error` after a failed reopen, `release_reason` once released, and
  each turn's `result_collected_at`. `/api/v1` marks a parked run
  `resumable`. Older records' `released_on_finish: true` still reads as a
  release.
- Headless dispatches ignore the setting (it records `false`); headless
  continuation is unchanged.

| State | Event | Next |
|---|---|---|
| live, idle | last turn's complete result delivered | parked: pane closed, no close notice |
| parked | follow-up, a slot free | live: resumed session, unconfirmed |
| parked | follow-up, every slot busy | queued reopen, still parked underneath |
| live, unconfirmed | hook names the run's session | live: an ordinary run again |
| live unconfirmed, or queued | other session, early exit, launch error, cancel, restart | parked (a failure to resume makes it unresumable) |
| parked | `leo_release`, or 7 days with no follow-up | released, worktree cleaned up under the usual rules |
| live, confirmed | idle, pane gone, caller gone, cancel, timeout | closed as before, with a close notice |

Known limitations: turns are attributed by the harness's own ids (claude's
`prompt_id`, the bridge's turn id, codex's `turn_id`), not by arrival order
or prompt text. A replayed or late hook for a finished turn is dropped for as
long as the turn is in the run's record, a Stop that beats its submit closes
the right turn, and a bridged claude (the leo-bridge mod) claims each sent
turn by the command id the mod stamps on it. The mod knows whose turn each
start is from claude's prompt.submit hook and the order prompts were made in,
never from their text, and reports a wake's origin; the one turn it cannot
place is a continuation the engine starts by itself while a send waits, which
takes the send's stamp. A Stop under an id no turn has seen waits a few seconds
while a sent turn is still waiting for its submit, and closes that turn only if
the submit never comes.
What remains is the tmux-paste path (codex, or claude without the bridge): a
submit that arrives after its send's ack window is matched to the send by
prompt text, so a human prompt with identical text can be mistaken for it, and
a human submit inside that window can claim the send. Claude also fires a
prompt queued into a running turn under that running turn's id and gives the
queued turn its own id only on its Stop, so without the bridge a human-queued
prompt that runs as its own turn after the Stop is not tracked as a turn.
Steering is claude-only: a send to a running codex, pi, antigravity or
headless dispatch is refused ("steering is not supported for …"), and a
bridged claude whose version rejects `wait: false` refuses it as unsupported.
An unbridged steer's fold is read from the session transcript at the turn's
Stop; a transcript that cannot say resolves the steer with that Stop. While a
bridged run's mod is reconnecting, a steer is refused as transient (its paste
could not be acknowledged).
Also, opencode is unsupported; hook reports are accepted even if forged.

An orchestrator flow looks like this:

```text
leo_dispatch(..., mode: "interactive") → end turn; the result arrives inline
→ leo_send_dispatch({id: "d-…", message: "Follow up"}) → end turn
→ leo_cancel({id: "d-…"})   (or leo_wait(["d-…#2"]) to block in-turn)
```

## Permission prompts

An interactive claude dispatch routes its tool permission prompts to the
orchestrator instead of leaving them in the pane. Leo merges a
`PermissionRequest` hook (`leo dispatch permission`) into the dispatch's
`--settings` next to its turn hooks. When claude is about to ask, the hook
hands the request to the daemon and waits for an answer.

Meanwhile the run's status is `needs_input`, and its record and wait entries
carry `needs_input: {kind: "permission", tool, summary, request_id, input,
truncated}`. `summary` is the command, path, or URL the tool call acts on,
cut to 200 characters; `input` is the tool input verbatim as single-line
JSON, up to 4 KiB. When `truncated` is true, part of the call is not shown:
deny it, or deny with a reason asking for a smaller command, rather than
allowing it blind. Both come from the subagent, so `leo_wait` and the
notification render `tool`, `summary`, and `input` as one quoted JSON value
after an "untrusted tool call" marker, never as Leo's own text. `leo_wait`
returns as soon as any waited dispatch enters `needs_input`, the same way it
returns on a terminal state. A dispatch with notifications on also notifies
its caller, unless a wait already covers it.

Answer with `leo_send_dispatch {id, decision: "allow" | "deny", request_id,
reason?}` (HTTP: the same fields on `POST /api/dispatch/{id}/send`).
`request_id` is required, and one that is no longer pending is rejected as
stale. A denial tells the subagent it was denied by the orchestrator (with
the `reason`, when given), not to retry or route around it, and to report
back. A plain `message` sent to a
`needs_input` run is rejected with a hint to send a decision. A dispatch
subagent cannot answer prompts itself: its leo MCP refuses `decision`.

If no decision arrives within `defaults.dispatch.approval_timeout` (default
`30m`), the hook exits without one and claude shows its ordinary prompt in
the pane; the run goes back to `running`, and a later decision is rejected as
stale. The same happens if the prompt is answered in the pane first or the
turn ends. When an orchestrator turn is `needs_input`, its split pane is
parked in its background window (the decision is the orchestrator's) and
returns once the turn runs again; a user-typed turn's prompt never moves
the pane. Codex dispatches run with `-a never` and
never prompt; claude elicitation and question dialogs are not routed for
dispatch panes. (Supervised agents are different: their `AskUserQuestion`
reaches [Leo Chat](chat.md#questions-cards).)

## Daemon restarts

`leo update`, `leo service restart` or a daemon crash leaves the dispatches'
tmux panes running. At startup the new daemon checks each interactive run the
old one left open and **adopts** it when its pane is still alive and was
launched for that dispatch: the run keeps its id, its open turn and its slot,
and the turn's result reaches the caller as usual. Each run logs one
`service.log` line, `dispatch <id>: adopted (bridge)`, `adopted (hooks)` or
`settled: <reason>`, and its record notes `adopted_at`.

- **Settled instead.** A run whose pane is gone, dead or not its own, or whose
  turn was sent but never submitted, closes as `daemon restarted`, as before.
  A pane that is not the dispatch's own is never killed.
- **Bounded wait.** An adopted run must show life within
  `defaults.dispatch.adopt_timeout` (Go duration, positive, at most `1h`;
  default `2m`): its bridge reconnecting, a hook report, or its pane changing.
  Otherwise it closes as `daemon restarted`.
- **Finished while down.** A turn that ended while no daemon was listening is
  reconciled once its composer has sat idle for 15s: it finishes with the last
  assistant text from the session transcript, or is marked lost (`finished
  while the daemon was down; no result recovered`) when there is none.
- **Background work.** A turn that was waiting on background work, or that
  had started background tasks, is never finished from the transcript: no
  transcript shows whether its wait is over. Only its own reports (a Stop,
  or the wake that resumes it) settle it. If none arrives by
  `adopt_timeout` and the composer is idle, the turn is marked lost (`may
  have been waiting on background work when the daemon restarted; nothing
  reported how it ended`). Its slot is freed, the caller is told, and the run
  stays open for follow-ups. Background-task tracking starts empty; the next
  Stop repopulates it.
- **Older runs.** Runs launched before this release carry no launch tag, so
  they are adopted hook-driven: their mod is refused, and hooks and the pane
  drive them.
- **Parked runs** are left as they are: a restart neither settles nor
  cleans up a run parked for a follow-up. A reopen still waiting for its slot
  parks again (its turn ends `interrupted`), and a reopened pane the restart
  adopts is treated as resumed.
- **Headless runs** are unchanged: they settle as `daemon restarted`, and
  [headless continuation](#headless-continuation) picks them up.

A graceful restart (`leo service restart`, `leo update`) lists running
dispatches next to busy agents and never pauses them.

## Headless continuation

`leo_send_dispatch`, `leo dispatch send`, and `POST /api/dispatch/{id}/send`
also continue a terminal headless dispatch. Leo resumes the harness-native
session with the new prompt and returns the new turn ID (`d-…#2`, `#3`, and
so on). A wait on the run ID snapshots the latest turn when the wait begins;
a wait on an explicit older turn ID remains bound to that invocation.

Continuation requires the original session ID, unchanged template harness,
and an available workspace. A kept isolated worktree resumes in place without
resetting changes. A clean removed worktree is recreated from its retained
branch only while that branch still points to the recorded base commit, or from
the base commit itself when cleanup deleted a branch that pointed at it. Active
or still-reaping runs, missing sessions/templates/workspaces, changed
harnesses, unsupported adapters, and exhausted capacity (headless continuation
does not queue) are rejected before
the record is changed. (A closed interactive run is different: only one parked
after its result was delivered can be followed up, and it
[reopens](#close-on-delivery-and-reopen) a pane rather than running headless.)
Timeout and completion notification apply separately
to each invocation; elapsed active time and measured usage accumulate across
turns. Recorded output is append-only, so `dispatch output` and `watch` show
the complete session history.

## Headless viewer windows

Headless `leo_dispatch` opens a detached viewer on Leo's dedicated tmux server
(`tmux -L leo`), placed the same way as an interactive dispatch: usually a
split pane in the caller's own tmux window (subject to the `pane|window`
placement setting and the pane cap), falling back to a separate window when a
split isn't possible or the caller can't be resolved. If its caller is a live
supervised agent, a fallback window is added to that agent's `leo-<caller>`
session; otherwise Leo creates or reuses the `leo-dispatch` session. Either
way it's labeled `<label>·<hex4>`, using the run name when set or its
template otherwise; labels replace whitespace, `:`, and `.` with `-` and are
truncated to 24 characters. It runs `leo dispatch watch <id>` with
`remain-on-exit` enabled. The pane or window closes when a successful result
is collected: via `leo_wait`, `leo dispatch run`, or web `/api/dispatch/wait`,
or when its completion notification is delivered inline and confirmed (claude
callers; a pointer-only codex/opencode notification collects nothing). Collection also
removes a clean isolated worktree, keeping a dirty or unmerged one (an interactive run's
is deferred until its pane is gone), and a
second collection is a no-op; `leo_dispatch_output` keeps working afterwards.
An interactive dispatch's pane is never closed by collection. Failed, canceled, and timed-out runs remain open for
about one hour for post-mortem inspection. Use `leo dispatch watch <id>` to
replay the stream anytime. Tmux is observability only: any tmux failure is
logged and never prevents a dispatch from running. `leo_consult` does not open
a pane or window.

## Records and limits

Records live under `<state>/dispatches/`, with `0600` files in a `0700`
directory:

- `<id>.json` records caller, kind (`dispatch` or `consult`), template,
  harness, model, workspace, prompt, status, timing, terminal error/text, and
  for interactive runs mode, pane/session IDs, turns, and `steered`.
- `<id>.ndjson` contains timestamped harness events. Interactive streams also
  record turn and status transitions; malformed output is kept as raw text.

Headless status moves through `queued → running → done | failed | timeout |
canceled`. At most `defaults.dispatch.max_concurrent` runs (default 6, `0` =
unlimited) execute at once; queued work remains cancellable. Interactive slots are instead held per orchestrator turn. An
interactive dispatch started while every slot is busy is recorded `queued`
with no pane (`leo_dispatch` says so) and launches, placed as usual, once a
slot frees. `leo_cancel` on it finishes it `canceled` without opening a pane;
`leo_send_dispatch` on it is rejected until it has started, so `leo_wait` on
it first. The cap applies to new runs and queued follow-ups alike and is
re-read from the config on each dispatch or send.
Consult runs are capped at 30 minutes. Dispatch runs are unlimited unless
`timeout_seconds` (or CLI `--timeout`) is set. Leo retains the 20 newest
settled records and never prunes plausible in-flight runs, nor a parked run
(`retained: true`) before it is released.

## Example templates

Use separate templates when the worker and reviewer need different model or
permission profiles:

```yaml
templates:
  codex-implementer:
    harness: codex
    model: gpt-5.6-terra
    harness_options:
      permission_mode: workspace-write
  codex-reviewer:
    harness: codex
    model: gpt-5.6-sol
    harness_options:
      permission_mode: read-only
```

The subagent runs in the caller's cwd unless `cwd` overrides it.

An orchestrator can dispatch the implementation, then dispatch the reviewer
with the implementation's scope and request the review after it completes.
