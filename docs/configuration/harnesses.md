# Harnesses

A **harness** is the coding-agent CLI leo drives — `claude`, `codex`,
`opencode`, `antigravity` (Google's `agy`) and `pi` today. Every template and task picks a harness
(directly or via cascade) and configures it through a strictly validated
`harness_options:` map instead of a flat, harness-specific field list.

All three harnesses run every leo primitive: scheduled tasks (`leo run
<task>` / cron), ephemeral agents, and persistent tasks (`templates.*` and
`tasks.*` with `runtime: persistent`, which deliver into a template's
agent — see [Persistent Tasks](persistent-tasks.md)). The only thing that
stays claude-only is channel plugins — `codex` and `opencode` message via
leo's own MCP tools instead (see [Support matrix](#support-matrix) and
[Session driver semantics](#session-driver-semantics) below).

## Support matrix

| | `claude` | `codex` | `opencode` | `antigravity` | `pi` |
|---|---|---|---|---|---|
| Scheduled tasks (`leo run`) | ✅ | ✅ | ✅ | ✅ | ✅ |
| Ephemeral agents | ✅ | ✅ | ✅ | ✅ | ✅ |
| Persistent tasks | ✅ | ✅ | ✅ | ✅ | ✅ |
| Channel plugins (`channels:`/`dev_channels:`) | ✅ | ❌ (use `leo_send_message` MCP tool) | ❌ (use `leo_send_message` MCP tool) | ❌ (use `leo_send_message` MCP tool) | ❌ (use `leo_send_message` MCP tool) |

## Session driver semantics

Every harness drives a live agent (spawned directly, or ensure-exists'd as a
persistent task's target) the same way: a resident, interactive TUI process
lives inside the leo-managed tmux session (`leo-<name>`) for the whole
lifetime of the agent. Delivery is fire-and-forget: leo does not wait on (or
return) a synchronous per-turn result for any harness. `leo attach` and `leo agent attach` are a plain
`tmux attach` for all three harnesses — same status bar, same `Ctrl-b d`
detach, same remote-ssh attach flow, no per-harness special casing.

What differs is only session-id bookkeeping and per-harness launch
specifics:

- **`claude`.** `--session-id` is pinned up front at spawn time (the id is
  chosen by leo, not discovered). Recovery from a quick exit follows the
  existing ladder: `--session-id` → `--resume` → fresh. Leo launches agents
  with `--settings '{"crossSessionInbound":"accept"}'` and sends live
  `leo_send_message` traffic through Claude Code's per-session inbox socket;
  it falls back to the tmux paste-and-Enter path when socket delivery fails.
- **`codex`.** There's no start-time flag to choose a session id, so codex
  always launches fresh (`-a never`, approval policy hardcoded to "never")
  and leo discovers the session id **after the first turn** by scanning
  `~/.codex/sessions/YYYY/MM/DD/rollout-*.jsonl` for the newest rollout file
  whose recorded cwd matches the workspace, then stores it. A later
  restart/resume launches `codex resume <session-id>` instead of a fresh
  session. Workspaces are auto-trusted by pre-writing a
  `[projects."<dir>"]\ntrust_level = "trusted"` entry into
  `~/.codex/config.toml` before first spawn, so the "do you trust this
  directory?" dialog never appears. Recovery ladder: `resume <id>` → fresh
  (clearing the stored id). With `app_server: true`, messages go over a
  socket instead of a paste and the session id is followed live; see
  [App-server mode](#app-server-mode).
- **`opencode`.** Same discover-after-first-turn pattern: leo runs `opencode
  session list` after the first turn to find the new session id and stores
  it; a later restart/resume launches with `-s <session-id>`. Config,
  permissions, and the MCP bridge all ride the `OPENCODE_CONFIG_CONTENT`
  environment overlay set at spawn time — there is no separate config file
  leo writes to disk. Recovery ladder: `-s <id>` → fresh (clearing the
  stored id).

`idle_suspend_after` now works identically across all three harnesses — every
harness has a resident tmux TUI that can go dormant (tmux session killed) and
start again (relaunched with the stored session id), so the idle sweep no
longer skips codex/opencode. This applies equally to a persistent task's
target agent — see [Persistent Tasks → Idle-suspend interaction](persistent-tasks.md#idle-suspend-interaction).

**Migration note.** If you're updating from a pre-uniform-tmux-TUI build:
stale `~/.leo/state/opencode/*.json` (old server port/password state) and
`~/.leo/state/transcripts/*.log` (old per-turn codex/opencode transcripts)
files are inert under the new model and can be deleted manually. Any
running codex/opencode agent started under the old model must be
stopped and respawned to pick up the tmux-TUI supervise model — there is no
live in-place migration.

## What a harness is

Leo doesn't hardcode "Claude Code" into its config schema or argv builders
anymore. Instead, each supported CLI is an **adapter**: a small Go package
that knows how to validate its own options, translate a harness-neutral
launch spec into argv, and (for interactive harnesses) parse session/channel
state.

- Three adapters are registered today: `claude` (`internal/harness/claude`),
  `codex` (`internal/harness/codex`), and `opencode` (`internal/harness/opencode`).
- Adapters are **compiled-in Go, contributed by PR** — there is no runtime
  plugin mechanism for harnesses. (Don't confuse this with *channel*
  plugins — Telegram, Slack, etc. — which remain regular Claude Code plugins
  installed via `claude plugin install`.)

Adding a new harness means writing a new package under `internal/harness/`
and blank-importing it from `internal/config/harness.go`; it does not touch
any consumer's config shape beyond that adapter's own `harness_options` keys.

## Config shape

Every scope that used to accept flat claude fields now has two knobs:

- **`harness:`** — the adapter name for that scope. Optional; when unset on
  a template/task it cascades from `defaults.harness`, and
  `defaults.harness` itself falls back to the built-in default `claude` when
  unset. Applies to `defaults`, `templates.*`, and `tasks.*` — there is no
  separate top-level `harness:` key; `defaults` is the root of the cascade.
- **`harness_options:`** — a map of adapter-specific keys. The adapter named
  by that scope's resolved `harness:` strictly validates the map at config
  load and on every web-UI save: unknown keys, wrong value types, and
  invalid enum values are all rejected with a precise error.

```yaml
defaults:
  harness: claude   # optional; this *is* the built-in default
  model: sonnet
  harness_options:
    permission_mode: default
    allowed_tools: [Read, Grep]

templates:
  assistant:
    workspace: ~/.leo/workspace
    channels: [plugin:telegram@claude-plugins-official]
    harness_options:
      permission_mode: acceptEdits
      remote_control: true
      agent: leo
      allowed_tools: [Read, Edit, Bash]
      disallowed_tools: [WebFetch]

  coding:
    workspace: ~/agents
    harness_options:
      permission_mode: auto
      remote_control: true    # overrides defaults; unset inherits, else true

tasks:
  daily-briefing:
    schedule: "0 7 * * *"
    prompt_file: prompts/daily-briefing.md
    harness_options:
      permission_mode: bypassPermissions
    enabled: true
```

### Merge rules

- **`harness:` cascade**: scope value → `defaults.harness` → `claude`. A
  scope that names a harness must name a *registered* adapter, or config
  validation fails.
- **`harness_options:` merge**: `defaults.harness_options` is layered
  *underneath* a scope's own `harness_options`, one top-level key at a time —
  the scope's value for a given key always wins; it does not deep-merge
  nested values. This only happens when the scope resolves to the **same
  harness** as `defaults`; options never leak across harnesses (e.g. a
  `defaults.harness: codex` block's options are not merged into a
  `templates.foo` entry that sets `harness: claude`). This applies the same
  way whether a template backs ephemeral agents or a persistent task's
  target — the merge rule is per-scope, not per-primitive.
- **Template `remote_control` defaults to `true`.** It cascades like every other
  claude option (template, then `defaults.harness_options`), and when neither
  sets it, ephemeral agents launch with `--remote-control`
  (remote-controllable out of the box). Set it to `false` in either layer to
  turn it off.

## Claude option reference

These are the ten `harness_options` keys the `claude` adapter accepts.
Unknown keys are rejected.

| Key | Type | Meaning |
|---|---|---|
| `permission_mode` | string | One of `acceptEdits`, `auto`, `bypassPermissions`, `default`, `dontAsk`, `plan`. Passed as `--permission-mode`. |
| `bypass_permissions` | bool | Legacy fallback for `--dangerously-skip-permissions`. **Only consulted when `permission_mode` is empty** — set `permission_mode` instead where possible. Task-level `bypass_permissions` is now honored (previously only `defaults` respected it). |
| `remote_control` | bool | Enables `--remote-control` (claude.ai / mobile app attach). |
| `agent` | string | Path to a Claude Code subagent file, passed via `--agent`. |
| `allowed_tools` | list of strings | Tool whitelist, passed via `--allowed-tools`. |
| `disallowed_tools` | list of strings | Tool blacklist, passed via `--disallowed-tools`. |
| `append_system_prompt` | string | Extra text appended to the system prompt. |
| `mcp` | `inherit` or `none` | `none` starts Claude with a strict inline MCP configuration containing only Leo's bridge, or no servers at all when the run has no bridge; `inherit` leaves Claude's MCP configuration unchanged. See `mcp_servers` to add named servers under `none`. |
| `mcp_servers` | list of strings | With `mcp: none`, also load these user-scope servers, looked up by name in the run's own account config (top-level `mcpServers` of `$CLAUDE_CONFIG_DIR/.claude.json`, else `~/.claude.json`; `CLAUDE_CONFIG_DIR` comes from the environment the run launches with). The strict config then holds exactly the leo bridge plus the named servers, written to a private `0600` file under `state/mcp/` and passed as `--mcp-config <path>`, so definitions (which can carry tokens) never reach argv or logs; the file is removed when the dispatch is released or closed and stale ones are swept at daemon start. A name the account config does not define is skipped with a warning (daemon log, plus `leo_dispatch` and `leo dispatch run` output and the `leo dispatch watch` header); `leo` is reserved for the bridge. Ignored with a warning under an explicit `mcp: inherit`, which already loads every server. Dispatches (and consults) only: agents and scheduled tasks ignore it and log a notice. A more specific scope's list replaces the inherited one. A caller can add servers for a single dispatch with `additional_mcp_servers` (see [Additional MCP servers](dispatches.md#additional-mcp-servers)). |
| `plugins` | `inherit` or `none` | `none` disables every installed Claude plugin while preserving Leo lifecycle hooks; `inherit` leaves plugins enabled. |

For `leo_dispatch` only, both values default to `none` when neither the
defaults nor selected template explicitly sets that key. Set either key to
`inherit` to opt back in. This dispatch profile applies to headless and
interactive dispatches; ordinary agents and scheduled tasks retain their
existing argv and inherited configuration. The options follow the normal
defaults → template cascade.

For example, to give a lean dispatch template the headed Chrome server and
nothing else from the user scope:

```yaml
templates:
  research:
    harness: claude
    harness_options:
      mcp_servers: [chrome]   # mcp defaults to none for dispatches
```

Model validation is also delegated to the adapter. For `claude`, `model:` is
a **format check only** — any whitespace-free string passes, and empty means
"let claude choose". Claude Code resolves the name itself and accepts both
aliases (`sonnet`, `opus`, `haiku`, `fable`, plus `[1m]` long-context
variants where offered) and full model IDs (`claude-fable-5`). Leo does not
keep an allowlist: it would reject models released after whichever leo build
you happen to be running. An unknown model surfaces as a claude startup
error, not a config error — note that for a supervised agent that means a
restart-backoff loop rather than a message at save time, so check the model
name if an agent won't stay up.

`channels:` / `dev_channels:` remain top-level fields (not `harness_options`)
but are only valid on a **channel-supporting** harness. `claude` is the only
one today (`SupportsChannels() == true`); setting `channels:` on a scope
whose resolved harness doesn't support channels is a validation error.

## Codex option reference

`codex` runs every leo primitive — scheduled tasks, ephemeral agents, and
persistent tasks. Ephemeral agents and persistent-task targets drive a
resident TUI in tmux, described in
[Session driver semantics](#session-driver-semantics) above. One-shot
scheduled tasks (`leo run <task>` without `runtime: persistent`) stay
headless: each firing spawns a fresh `codex exec --json
--skip-git-repo-check [--model …] [--sandbox … | --approve-for-me]
[-c mcp_servers.leo.*…]
<message>` and leo parses the JSON event stream.

| Key | Type | Meaning |
|---|---|---|
| `permission_mode` | string | One of `read-only` (codex's own default when unset), `workspace-write`, `danger-full-access`, `approve-for-me`. The first three are passed as `--sandbox`; `approve-for-me` is passed as `--approve-for-me` instead. Shares its name with claude's `permission_mode` but not its values. The defaults cascade never merges harness_options across harnesses (see [Merge rules](#merge-rules)), and the two value sets are disjoint, so a stale claude value left behind by a hand-edited `harness:` flip is rejected at validation rather than silently applied. |
| `app_server` | bool | Deliver messages to supervised agents over codex's app-server socket instead of pasting into the TUI. Default `false`. Experimental; needs codex 0.180.0 or newer. With it on, `approve-for-me` stays in force after `/new` and `/clear`. See [App-server mode](#app-server-mode). |

Other things to know:

- **Git metadata and `.agents` are re-opened in the sandbox.** Codex's
  `workspace-write` sandbox deliberately keeps `.git`, `.agents`, and
  `.codex` under each writable root read-only, which breaks unattended
  commits (`git add` cannot create `.git/index.lock` — and in a linked git
  worktree the real git dir lives outside the workspace entirely) and
  project-skill creation. Under the default approval policy `never` there is
  no escalation path at all, so leo grants these back explicitly: every
  launch appends `-c sandbox_workspace_write.writable_roots=[…]` covering
  the workspace's `.agents` dir plus the resolved git dir and git common
  dir (worktree-aware). Inert unless the effective sandbox is
  `workspace-write` — which covers both `permission_mode: workspace-write`
  and `permission_mode: approve-for-me`. Note this override replaces any
  `sandbox_workspace_write.writable_roots` set in `~/.codex/config.toml`.
- **`permission_mode: approve-for-me` is the one non-`never` approval mode.**
  Codex's `--approve-for-me` is a self-contained preset: it implies the
  `workspace-write` sandbox, sets approval policy `on-request`, and routes
  every escalation to codex's *automatic* approval reviewer
  (`approvals_reviewer = "auto_review"`) rather than to a human. Codex's own
  CLI rejects `--approve-for-me` alongside either `--sandbox` or
  `--ask-for-approval`, which is why leo models all four values as one
  mutually-exclusive `permission_mode` enum instead of separate sandbox and
  approval knobs — and why leo drops its usual `-a never` pinning for this
  value only.

  It stays safe for unattended use: when the reviewer *denies* an escalation,
  the denial is returned to the model as a developer message ("Auto-reviewer
  denied the action … stop and request user input"), so the turn ends with
  the agent asking a question in-band. It does **not** raise a blocking TUI
  modal, so it cannot strand the readiness probe or swallow injected
  messages. Reviewer timeouts and a per-turn escalation cap behave the same
  way. Note the reviewer is a model making a judgement call, so this is a
  weaker boundary than a sandbox — prefer `workspace-write` unless an agent
  genuinely needs to escalate.

- **No `approval:` key.** Approval policy is not independently settable:
  headless `codex exec` has no approval flag at all, and the TUI is pinned to
  `-a never` for unattended parity. Setting `harness_options.approval` is
  rejected: `option "approval" is not supported: use "permission_mode:
  approve-for-me" for auto-reviewed approvals, or leave unset for approval
  policy "never" (unattended sessions)`.
- **No `append_system_prompt`.** Codex's equivalent mechanism is a workspace
  `AGENTS.md` file, not a CLI flag. Setting the key is rejected: `option
  "append_system_prompt" is not supported: codex has no append-system-prompt
  equivalent (use the workspace AGENTS.md)`.
- **Model is free-form.** `codex.ValidateModel` only rejects whitespace; the
  actual model name is validated server-side by codex (an invalid one fails
  the run with a `model_not_found` error, not a leo validation error). An
  unset `model:` **does not** inherit `defaults.model` across harnesses — see
  [Cross-harness model cascade](#cross-harness-model-cascade) below.
- **`max_turns` is ignored.** Codex has no per-turn cap leo can drive; the
  value validates but has no effect.
- **Auth** is `CODEX_API_KEY` set in the task's `env:`, or ambient `codex
  login` state on the host running leo. Leo does not manage codex
  credentials.
- **`--skip-git-repo-check` is always passed.** Leo workspaces are frequently
  not git repos, and codex refuses to run in one otherwise.
- **Resume** happens via codex's own thread mechanism
  (`codex exec resume <thread-id>` under the hood) — leo persists the
  `thread_id` it reads from the `thread.started` event and passes it back on
  the next invocation for the same task.
- **MCP bridge.** When the web UI is enabled **and** leo can read a non-empty
  `state/api.token` file, leo injects its own MCP server into each invocation
  via per-invocation `-c mcp_servers.leo.*` overrides — no config-file
  mutation. (Web-enabled-but-no-token is not an error; leo silently skips
  wiring the bridge in, since the leo MCP server would be doomed to
  authenticate anyway.) This includes
  `mcp_servers.leo.default_tools_approval_mode="approve"`, scoped to just the
  leo server: without it, headless codex auto-cancels every MCP tool call
  (`user cancelled MCP tool call`) even though the turn still completes with
  exit 0.
- **Messaging** goes through leo's `leo_send_message` MCP tool — codex has no
  channel-plugin concept (`SupportsChannels() == false`).

### App-server mode

By default leo delivers a message to a codex agent by pasting it into the TUI.
With `app_server: true` the agent's tmux pane runs its own `codex app-server`
with the TUI attached to it, and leo delivers over that server's socket:

```yaml
templates:
  codex:
    harness: codex
    harness_options:
      permission_mode: workspace-write
      app_server: true
```

Codex marks the app-server as experimental, so its protocol can change between
releases. Leo needs codex 0.180.0 or newer, and 0.180.0 is the only version it
has been checked against.

What changes for the agent:

- A message does not touch a draft in the composer.
- A message sent while codex is working joins the running turn.
- [Leo Chat](chat.md#delivery) captures replies, so the agent does not have to
  call `leo_chat_post`.
- The stored session id follows `/new` and `/clear`.

A resumed conversation gets the template's `model` and permissions, as it does
without `app_server`, whatever it was saved with: the approval policy, the
sandbox with its network access and writable directories, and, for
`approve-for-me`, the approvals reviewer. It also runs in the agent's current
workspace, even if it was saved in another (as after `leo agent move`; without
`app_server`, codex stops to ask which directory to use). Without a `permission_mode` it gets
the sandbox a new conversation would. With the other modes a saved automatic
reviewer is kept, which does nothing while codex never asks for approval.

With a `model` on the template, the saved reasoning effort is dropped for the
one in `~/.codex/config.toml`; without one, the conversation keeps its saved
model and effort. A model you pick with `/model`, or permissions you pick with
`/permissions`, hold until the agent's next launch, including through a leo
daemon restart. A conversation you switch to with `/resume` keeps its own saved
settings, with or without `app_server`.

`leo attach` still shows the normal TUI. The server belongs to the pane: it ends
when the TUI exits and keeps running through a leo daemon restart. If it
crashes, the agent is relaunched and resumes its conversation, but a draft in
the composer is lost.

**Server log.** The app-server's output, including errors such as an
unreachable MCP server, goes to `~/.leo/state/codex/logs/<launch>.log` (mode
0600, in a 0700 directory), not to the pane, where it would be drawn over the
TUI. Its lines can contain private URLs, so leo does not copy them into the
daemon log. Each launch has its own file, cut back to its newest half when it
passes 1 MiB; leo keeps the logs of running agents and of the last few launches
that ended. The lines in the daemon log about an app-server that failed to
start or stopped answering name the file.

The option applies when the agent next restarts or starts
(`leo agent restart <name>`). Conversations carry over when you turn it on and
when you turn it off. It covers supervised agents, including the ones behind
persistent tasks. One-shot tasks and `leo_dispatch` runs ignore it.

**Fallback.** Leo runs codex without the app-server, exactly as with the option
off, when:

- codex is older than 0.180.0 or its version cannot be read, or
- the launch forks a conversation (`leo agent copy`), because over the
  app-server the fork would keep the original's permissions, or
- the app-server does not start or cannot be reached, or
- the conversation being resumed cannot be loaded with the template's
  permissions: codex refuses, or it takes more than 45 seconds, as a very large
  one or a slow `required` MCP server can.

While a conversation loads, Leo Chat messages and tasks wait for it. A message
sent over the HTTP API or `leo_send_message` waits at most 25 seconds, then
reports that the agent did not take it.

The reason is in the daemon log (`leo service logs`, or
`~/.leo/state/service.log`), on a line with the agent's name and
`runs codex directly:`. Leo tries the app-server again at the agent's next
launch.

A single message can also fall back. If the app-server certainly did not take
it, leo pastes it and logs
`did not take a message over its app-server, pasting it`. If it may have
arrived, leo does not paste it, because that could deliver it twice; see
[Leo Chat → Delivery](chat.md#delivery) for what you see then.

**`approve-for-me` lasts longer.** With `app_server` on, `approve-for-me` stays
in force after `/new` and `/clear`: the new conversation also has the
`workspace-write` sandbox and codex's automatic approval reviewer. Without
`app_server`, a conversation started with `/new` or `/clear` instead takes any
sandbox, approval policy or reviewer that `~/.codex/config.toml` sets.

**Limitation: `/resume`.** When you switch to an older conversation with
`/resume` in the TUI, codex does not announce it until that conversation's next
turn. A message leo sends before then goes to the previous conversation and does
not show in the TUI. Send something yourself after `/resume` and later messages
go to the right place.

**Limitation: `leo agent copy`.** On codex 0.180.0, copying a codex agent into
another directory does not work, with or without `app_server`. With it, codex
fails with "Cannot verify saved permissions when forking into another
directory"; without it, the copy waits at a directory prompt.

**Permission check.** In this mode the sandbox, the approval policy and, for
`approve-for-me`, the approvals reviewer are set on the server. Leo compares them
with what codex reports, once when the agent comes up and again after its first
turn. With any other `permission_mode` leo sets no reviewer and does not check
it. On a mismatch it logs an error and posts a note
in the agent's Leo Chat thread, starting "Codex is not using the permissions Leo
asked for". Leo does not stop the agent. If you did not intend the difference,
stop it and check the codex version and `~/.codex/config.toml`. Permissions you
change in the TUI after that first turn are not reported.

## Opencode option reference

`opencode` runs every leo primitive — scheduled tasks, ephemeral agents, and
persistent tasks. Ephemeral agents and persistent-task targets drive a
resident TUI in tmux, described in
[Session driver semantics](#session-driver-semantics) above. One-shot
scheduled tasks (`leo run <task>` without `runtime: persistent`) stay
headless: each firing spawns a fresh `opencode run --format json --dir
<workspace> [--model …] [-s <session-id>] <message>` and leo parses the JSON
event stream.

| Key | Type | Meaning |
|---|---|---|
| `permission` | map | Per-tool permission: `allow`, `ask`, or `deny`, or a nested pattern map of the same (e.g. `{bash: {"git push *": ask}}`). Delivered via a per-spawn config overlay — see below. |

Other things to know:

- **Delivery mechanism.** `permission` (and leo's MCP bridge entry) are not
  passed as argv — opencode's permission system is config-only. Leo builds a
  JSON overlay and sets it as the `OPENCODE_CONFIG_CONTENT` environment
  variable for that one spawn. Opencode deep-merges this over the user's own
  `opencode.json`/global config; leo never mutates that file.
- **Model must be `provider/model`.** `opencode.ValidateModel` rejects
  anything without a `/`, e.g. `anthropic/claude-sonnet-4-5`. An unset
  `model:` does not inherit `defaults.model` across harnesses — see
  [Cross-harness model cascade](#cross-harness-model-cascade) below.
- **`max_turns` is ignored**, same as codex.
- **No `append_system_prompt`.** Rejected: `option "append_system_prompt" is
  not supported: opencode has no append-system-prompt equivalent (use
  AGENTS.md or the instructions config)`.
- **Leo's nudge goes through the global AGENTS.md.** Every harness gets a
  small system-prompt nudge pointing the agent at the `leo_skill` MCP tool
  (see [Directory Structure](workspace-structure.md)), but opencode has no
  per-invocation system-prompt flag. Instead, the daemon maintains a managed
  block (delimited by `<!-- BEGIN LEO (managed) -->` / `<!-- END LEO
  (managed) -->`) inside opencode's global `~/.config/opencode/AGENTS.md`
  (or `$XDG_CONFIG_HOME/opencode/AGENTS.md`), which opencode merges with any
  project-level `AGENTS.md` rather than overwriting. Only the managed block
  is ever touched; the rest of the file — including content you've written
  yourself — is left alone. This only happens when opencode is actually
  configured somewhere in `leo.yaml`.
- **Resume** uses opencode's own session IDs (`-s ses_…`), read from the
  `sessionID` field present on every event in the stream.
- **MCP bridge** rides in the same `OPENCODE_CONFIG_CONTENT` overlay, under a
  `mcp.leo` entry, gated the same way as codex's — web UI enabled **and** a
  readable, non-empty `state/api.token`.
- **Parsing quirks leo works around:**
  - *EOF-as-turn-end.* Older opencode versions can omit
    the terminal `step_finish` event on a truncated `--format json` stream (upstream
    [#26855](https://github.com/sst/opencode/issues/26855)); leo treats
    reaching EOF as the end of a turn rather than requiring `step_finish`.
  - *In-stream errors fail the attempt even on exit 0.* Opencode sometimes
    exits `0` after emitting an `error` event mid-stream. Leo parses the
    stream and treats any `error` event as a failed attempt regardless of
    the process exit code — this is a deliberate cross-harness behavior
    change (claude exits non-zero on real errors, so this path is
    effectively unreachable there).
- **Messaging** goes through `leo_send_message`, same as codex —
  `SupportsChannels() == false`.

## Agent shells don't see `TMUX`

Supervised agents run inside panes of leo's tmux server, so `TMUX` and
`TMUX_PANE` would otherwise reach every shell command an agent runs. A bare
`tmux kill-server` would then stop leo's server and every agent with it.
Leo keeps both variables for the harness process, its hooks and its MCP
servers, and hides them from the agent's own shell commands:

- **claude**: a SessionStart hook appends `unset TMUX TMUX_PANE` to
  `$CLAUDE_ENV_FILE`, which claude runs before each Bash command.
- **codex**: leo passes `-c shell_environment_policy.exclude=["TMUX","TMUX_PANE"]`.
  That replaces any `shell_environment_policy.exclude` in your own
  `config.toml` for leo-launched codex sessions.
- **opencode**: a leo plugin sets both to empty strings in its `shell.env`
  hook. opencode merges the hook's env over the process env, so deleting a
  key would have no effect.

A command that names its server (`tmux -L leo ...` or `tmux -S <path> ...`)
still works. A bare `tmux` command now goes to the default server under
`$TMUX_TMPDIR`. Agents that are already running pick this up the next time
they launch.

## Antigravity option reference

`antigravity` drives Google's Antigravity CLI (`agy`, verified against
1.5.20) for every leo primitive. Scheduled tasks run headless
(`agy --output-format json [flags] --print=<prompt>`, one JSON result per
run); agents, persistent-task targets and interactive dispatches drive the
resident TUI in tmux (see [Session driver semantics](#session-driver-semantics)).

| Key | Type | Meaning |
|---|---|---|
| `mode` | string | One of `accept-edits`, `auto`, `plan`. Passed as `--mode`. |
| `skip_permissions` | bool | Passes `--dangerously-skip-permissions`. agy has no approval cards in leo, so an unattended agent that should act on its own needs this. |
| `add_dirs` | list of strings | Extra directories, each passed as `--add-dir` (merged with leo's own, deduplicated). |

Setup:

- **Install** with `brew install --cask antigravity-cli`. `leo doctor` checks
  the binary, its version and its sign-in whenever the config uses
  `antigravity`.
- **Quarantine.** A Homebrew cask binary that still carries
  `com.apple.quarantine` can hang silently at launch. `leo doctor` reports a
  hung `agy --version` and prints the exact fix:
  `xattr -dr com.apple.quarantine /opt/homebrew/Caskroom/antigravity-cli/<version>`.
- **Sign in once** by running `agy` yourself, or use API-key mode: set
  `"modelProvider": "gemini"` in `~/.gemini/antigravity-cli/settings.json`
  and give the template or task `env: {GEMINI_API_KEY: …}`. Leo never answers
  agy's sign-in, theme or terms screens: a delivery into a pane showing one
  fails with ``agy is not signed in: run `agy` once and sign in`` (or the
  first-run equivalent).
- **Model.** Use agy's slugs (`agy models`), e.g. `gemini-3.1-pro-low`. A
  slug that already names an effort conflicts with `effort:`, and agy rejects
  the launch. An unset `model:` does not inherit a claude `defaults.model`
  (see [Cross-harness model cascade](#cross-harness-model-cascade)); set it
  explicitly when `defaults.harness` is antigravity too.

How leo hooks in:

- **The leo plugin.** Before any launch leo installs (or refreshes) a plugin
  named `leo` with `agy plugin install` under `~/.gemini/config/plugins/leo/`,
  staged in `~/.gemini/leo/`. It carries leo's MCP server (agy lists it as
  `leo_leo`) and the hooks (`leo hook antigravity <event>`) that report turns
  to dispatches, record conversation ids and inject leo's system context. The plugin is global, so it also loads in your own
  agy sessions; there, with no leo session in the environment, the hook
  passes everything through and `leo mcp-server` serves no tools. A
  refreshed plugin takes effect when agy next starts. leo refuses to launch
  agy when the installed hook files differ from what it generated or when
  the plugin is disabled (agy keeps a disablement across reinstalls); run
  `agy plugin enable leo` to fix the latter.
- **Workspace trust** rides in argv (`--settings {"trustedWorkspaces":[…]}`)
  for that launch only; leo writes nothing into your agy settings.
- **System context.** agy has no system-prompt flag and never shows MCP
  server instructions to the model, so leo passes its nudge in
  `LEO_AGY_SYSTEM_CONTEXT` and the plugin's SessionStart hook injects it as a
  system message. SessionStart fires at the first prompt of a new
  conversation, not on `--conversation` resume; a resumed conversation keeps
  the context it got the first time.
- **Session ids.** agy cannot take a pre-issued id. The SessionStart hook
  records the conversation id for the leo process, and the driver reads it
  back; restarts and reopens resume with `--conversation <id>`.
- **No approval cards.** agy has no permission or notification hook, so an
  agy dispatch cannot route permission prompts to the orchestrator. Use
  `skip_permissions: true` for unattended work.
- **No granted reads.** leo refuses read-granted (`target_agent`) dispatches
  on agy. agy runs a workspace's own `.agents/hooks.json` and other
  `.agents/` customizations whether or not the workspace is trusted, and
  nothing turns that off, so a read of another agent's repo would run that
  repo's hooks. Use a claude or codex template for granted reads.
- **Dispatched sessions** lose agy's own subagent tools, as for the other
  harnesses.
- **Interrupts.** Escape cancels a running turn; Ctrl-C at idle only arms
  agy's exit, and leo's abort (Escape, then Ctrl-C) never exits it. agy
  fires no Stop hook for an Escape, so leo reads the interruption off an
  interactive dispatch's pane (agy idle, its `⎿  Interrupted` line last) and
  closes the turn as interrupted.
- **Messaging** goes through `leo_send_message` (`SupportsChannels() ==
  false`).

## Pi reference

`pi` drives [pi](https://github.com/earendil-works/pi-coding-agent)
(`@earendil-works/pi-coding-agent`, verified against 1.7.0) for every leo
primitive. Scheduled tasks and headless dispatches run
`pi -p --mode json [flags] -- <prompt>`; agents, persistent-task targets and
interactive dispatches drive the TUI in tmux (see
[Session driver semantics](#session-driver-semantics)). pi takes no
`harness_options`: any key is rejected at validation.

Setup:

- **Install** with `npm install -g @earendil-works/pi-coding-agent`.
  `leo doctor` checks the binary and its version whenever the config uses
  `pi`.
- **Auth is yours.** Log in once by running `pi` and `/login`, or give the
  template or task the provider's API key in `env:`. Leo never answers pi's
  login. pi takes a prompt it has no credentials for and goes idle without
  starting a turn, so leo's extension closes a dispatch turn in that state
  with ``pi is not logged in: run `pi` and /login``; a failed delivery into a
  pane showing pi's "No API key found" error reports the same. A headless run
  with no key exits 1 with pi's own message.
- **Model** is pi's `provider/id` form, e.g. `anthropic/claude-sonnet-5`;
  leo checks only that it has no whitespace. An unset `model:` does not
  inherit a claude `defaults.model` (see
  [Cross-harness model cascade](#cross-harness-model-cascade)).
- **Effort** maps to `--thinking`: `off`, `minimal`, `low`, `medium`, `high`,
  `xhigh` or `max`.
- **fd and rg.** pi downloads `fd` and `rg` into its agent dir's `bin/` on
  first start when it finds them neither there nor on `PATH`. Leo launches pi
  on a fresh overlay agent dir (below), so without them every new overlay,
  each dispatch included, downloads them again. Install both
  (`brew install fd ripgrep`) or run `pi` once yourself; `leo doctor` warns
  when neither is found.

How leo hooks in:

- **The overlay agent dir.** Every launch runs with
  `--agent-dir <cache>/leo/pi/overlays/<identity>-<hash>` (`agent-<name>`,
  `task-<name>` or `dispatch-<id>`, plus a hash of the agent dir it links;
  `<cache>` is the OS user cache dir). The overlay symlinks every entry of
  the agent dir the launch would use on its own (`$PI_CODING_AGENT_DIR`, else
  `$HOME/.pi/agent`, read from the template's, task's and named environments'
  `env:` over the daemon's), so auth, models, settings, extensions and
  sessions are that account's, and adds a generated `mcp.json`: your
  servers plus leo's (`exposure: direct`), with leo's replacing any server of
  yours named `leo`. Leo never edits `~/.pi/agent/mcp.json`. Leo's entry
  carries no secrets: the server inherits its identity and token from pi's
  environment. Leo creates `~/.pi/agent/sessions` if it is missing, and
  nothing else in `~/.pi`.
- **Project trust.** Launches pass `--approve`, which trusts the workspace's
  `.pi/` for that process only (nothing is written), so pi never stops on its
  trust dialog. Read-only dispatches pass `--no-approve` instead.
- **The leo-turns extension.** Interactive launches load leo's extension
  with `-e`. In a dispatch it reports turns to the daemon (the payloads
  `leo dispatch report` sends for claude and codex). It records pi's session
  id for the driver, and it unsets `TMUX` and `TMUX_PANE` in the agent's bash
  commands (see [Agent shells don't see `TMUX`](#agent-shells-dont-see-tmux)).
- **System context** rides `--append-system-prompt`. pi summarizes MCP server
  instructions only for servers it does not expose directly, so leo adds its
  progress guidance there too.
- **Session ids.** pi mints its own id. The extension records it, and
  restarts, reopens and moves resume with `--session-id <id>`. A copy's first
  launch forks with `--fork <src>`.
- **No approval cards.** pi has no permission prompts, so a pi dispatch has
  nothing to route to the orchestrator: its tools run unprompted.
- **Read-only dispatches** (granted reads) declare only `read`, `grep`,
  `find`, `ls` and leo's MCP tools (`--tools`), load no extension except pi's
  MCP support (`-ne -e builtin:mcp`), and get an overlay `mcp.json` with leo's
  server alone. pi has no OS sandbox: bash, edit and write are never declared.
- **Interrupts.** Escape aborts a running turn. A second Escape on an idle
  editor opens pi's session tree, and two Ctrl-C exit pi, so leo's abort
  sends Escape only while the pane reads busy.
- **Messaging** goes through `leo_send_message` (`SupportsChannels() ==
  false`).

## Leo MCP tool timeouts

Every harness enforces its own per-tool MCP deadline, and every one of them is
shorter than the work some leo tools legitimately do — `leo_consult` runs a
full agent and may take tens of minutes. Left alone, the coding agent kills
the call and reports a generic harness timeout, hiding leo's own structured
one.

So leo owns the deadline and tells each harness about it. The ceiling
(`leomcp.ToolTimeout`, currently **32 minutes** — the consult run deadline
plus margin) is handed to whichever adapter is launching, and each renders it
through its native knob:

| Harness  | Knob                                | Scope       |
| -------- | ----------------------------------- | ----------- |
| claude   | `MCP_TOOL_TIMEOUT` env (ms)         | **process-global** — no per-server form exists, so this lifts the ceiling for every MCP server in that agent |
| codex    | `-c mcp_servers.leo.tool_timeout_sec` | leo's server only |
| opencode | `mcp.leo.timeout` (ms) in `OPENCODE_CONFIG_CONTENT` | leo's server only |
| antigravity | none — agy's plugin MCP config has no timeout knob; agy's own default stands | — |
| pi       | `timeout` (seconds) on leo's entry in the overlay `mcp.json` | leo's server only |

Neither the ceiling nor the consult deadline is user-configurable; both are
constants, ordered so that leo's deadline always expires first and the caller
gets leo's error rather than the harness's. Nothing is set when the leo MCP
bridge isn't wired (a consultant subprocess, for instance) — the harness's own
default stands.

## Cross-harness model cascade

`defaults.model` **does not** cascade to a task whose resolved harness
differs from `defaults.harness` — model identifiers are harness-specific
(`opus` means nothing to codex; codex/opencode need their own model strings),
so leaking a claude default into a codex or opencode task would silently pass
garbage. Concretely: if `tasks.t.harness: codex` (or `opencode`) and
`tasks.t.model` is unset, `TaskModel` returns `""` regardless of what
`defaults.model` is set to — an empty model means "let the harness pick its
own default." The fall-through to `defaults.model` (then the built-in
default) only applies when the task's resolved harness matches
`defaults.harness`.

## Example: codex and opencode tasks

```yaml
defaults:
  harness: claude
  model: sonnet

tasks:
  codex-refactor:
    schedule: "0 3 * * *"
    prompt_file: prompts/codex-refactor.md
    harness: codex
    model: gpt-5.3-codex
    harness_options:
      permission_mode: workspace-write
    env:
      CODEX_API_KEY: ${CODEX_API_KEY}
    enabled: true

  opencode-triage:
    schedule: "0 9 * * *"
    prompt_file: prompts/opencode-triage.md
    harness: opencode
    model: anthropic/claude-sonnet-4-5
    harness_options:
      permission:
        bash: ask
        edit: allow
    enabled: true
```

Note there is no `approval:` key for codex — approval policy is fixed at
`never` for headless exec and isn't configurable.

## Migration table

Every flat claude field that used to live directly on `defaults`,
`templates.*`, or `tasks.*` moved one level down, under `harness_options`,
with the same key name (shipped in v0.8.0, 2026-07-11):

| Old field | New field |
|---|---|
| `permission_mode` | `harness_options.permission_mode` |
| `bypass_permissions` | `harness_options.bypass_permissions` |
| `remote_control` | `harness_options.remote_control` |
| `agent` | `harness_options.agent` |
| `allowed_tools` | `harness_options.allowed_tools` |
| `disallowed_tools` | `harness_options.disallowed_tools` |
| `append_system_prompt` | `harness_options.append_system_prompt` |

For example:

```yaml
# before
templates:
  assistant:
    permission_mode: acceptEdits
    remote_control: true

# after
templates:
  assistant:
    harness_options:
      permission_mode: acceptEdits
      remote_control: true
```

The old flat fields are no longer detected or rejected — a stray
`permission_mode:` (etc.) at the top level of a scope is now silently
ignored as an unknown YAML key (the loader is non-strict) rather than
producing a validation error. Move it under `harness_options:` to have
it take effect.

### `providers:` is gone

The entire `providers:` top-level section and every scope's `provider:`
field have been removed — there is no replacement config key. Leo no longer
brokers named third-party endpoints; it delegates that entirely to the
harness's own environment.

For claude, point a scope at a third-party Anthropic-Messages-compatible
endpoint (z.ai GLM, OpenRouter, Moonshot, DeepSeek, MiniMax, …) using its
existing per-scope `env:` map:

```yaml
templates:
  scout:
    workspace: ~/agents/scout
    env:
      ANTHROPIC_BASE_URL: https://api.z.ai/api/coding/paas/v4
      ANTHROPIC_AUTH_TOKEN: ${GLM_API_KEY}
```

`env:` works the same way on `tasks:` — both oneshot tasks and
persistent tasks with an implicit target (`runtime: persistent` with no
`template:`) can target a custom endpoint:

```yaml
tasks:
  nightly-report:
    schedule: "0 6 * * *"
    prompt_file: nightly-report.md
    env:
      ANTHROPIC_BASE_URL: https://api.z.ai/api/coding/paas/v4
      ANTHROPIC_AUTH_TOKEN: ${GLM_API_KEY}
```

This is the same mechanism `providers:` used internally to inject
`ANTHROPIC_BASE_URL`/`ANTHROPIC_AUTH_TOKEN` — it just skips the indirection
of a named provider table, and there's no more `api_key_cmd`/`default_model`
convenience layer; resolve secrets into `env:` values yourself (e.g. with a
wrapper script or your shell's env before `leo` reads its own environment).

**Model names pass through.** `model:` is validated by the resolved harness
regardless of `env:` overrides, but for `claude` that check is format-only
(no whitespace), so an endpoint-specific model identifier is accepted as-is
and forwarded via `--model`. Leaving `model:` unset and letting the proxy on
the other end of `ANTHROPIC_BASE_URL` pick a default also works. Whether the
identifier resolves is between the CLI and your endpoint — leo does not
second-guess it.

## Validation behavior

Every one of these mistakes is caught at config load (`leo validate`, CLI
startup, daemon boot) and before every web-UI config save. Each error names
the exact scope and the exact field:

```
providers: this section has been removed — see docs/configuration/harnesses.md
```

(The old flat-field migration errors, e.g. `templates.foo.permission_mode has
moved to templates.foo.harness_options.permission_mode`, were removed once
the migration had shipped for long enough — those fields are now silently
ignored unknown keys instead. `providers:` remains a hard error since there
is no replacement key to auto-detect a typo against.)

Other harness-related validation errors follow the same style:

- An unregistered `harness:` name: `defaults.harness "foo" is not a registered harness (available: claude, codex, opencode)`.
- An unknown `harness_options` key, wrong type, or invalid enum value:
  reported by the adapter's `DecodeOptions`, e.g. `defaults.harness_options: unknown option "foo" (valid: agent, allowed_tools, append_system_prompt, bypass_permissions, disallowed_tools, permission_mode, remote_control)`.
- `channels:`/`dev_channels:` on a harness that doesn't support them:
  `templates.foo.channels: the codex harness does not support channel plugins; use leo's MCP tools for messaging`.
- A kind the harness can't run: the literal error text baked into
  `internal/config/config.go` is `templates.foo.harness: the <name> harness
  cannot run ephemeral agents yet (only scheduled tasks) — see
  docs/configuration/harnesses.md` (same pattern for a `runtime: persistent`
  task's `.harness` → "cannot run persistent tasks yet (persistent tasks
  deliver into agents)"). This is dead code for every built-in harness
  today — `claude`, `codex`, and `opencode` all pass `SupportsKind` for
  every primitive (see [Support matrix](#support-matrix)) — it only fires
  for a future harness whose adapter doesn't implement `SupportsKind` for a
  given kind.

If you hit any of these on an existing `leo.yaml`, move the named field
under `harness_options` (or drop `provider`/`providers` and switch to
`env:`) and re-run `leo validate`.

## Web UI

The web UI's Defaults, Tasks, and Templates forms all
edit `harness:` and `harness_options:` directly — there is no separate
"harness" management page; the adapter registry backs an ordinary form field.

- **Harness dropdown.** Every one of those three forms has a `Harness` field
  (`internal/web/schema/registry.go`'s `fHarness()`) rendered as a
  `KindSelect` over the `"harnesses"` option source, which lists
  `harness.Names()` — the registered adapter names (`claude`, `codex`,
  `opencode`) — with an empty first entry labeled "inherit"
  (`internal/web/schema/options.go`'s `TryFor("harnesses")` /
  `namedKeys`). Leaving it unset falls through the same
  scope-then-`defaults`-then-built-in-`claude` cascade the CLI/YAML path
  uses.
- **Harness-options sub-form.** Changing the dropdown fires an htmx
  `GET /web/partials/harness-options` request (`hx-get` wired in
  `internal/web/templates/components/form.html`, handled by
  `handleHarnessOptionsPartial` in `internal/web/handlers_harness.go`),
  which swaps in a typed sub-form for the newly selected adapter via
  `harness.Harness.OptionsSchema()`
  (`internal/web/templates/components/harness_options_partial.html`
  re-rendering the `harness_options` template). Each `OptionField` picks its
  control by `Type` (`internal/harness/options.go`,
  `internal/web/templates/components/harness_options.html`):
  - `OptionBool` → a tri-state `<select>` (inherit / on / off) — bools are
    tri-state because unset must stay distinguishable from `false` under the
    key-wise `harness_options` cascade, not a two-state checkbox.
  - `OptionEnum` → a `<select>` populated from `EnumValues`.
  - `OptionString` → a plain text input (used for `agent`, which also
    resolves a `Source: "agents"` option list — the claude sub-agent names
    the running web server can list — falling back to a plain input if that
    source can't be resolved).
  - `OptionStringList` → a single text input parsed as comma-separated
    values on submit (`ApplyHarnessOptions` in
    `internal/web/schema/harnessform.go`).
  - `OptionText` → a multi-line `<textarea>`.
  - `OptionYAMLMap` → a multi-line `<textarea>` parsed as YAML on submit.

  Concretely, per adapter (`OptionsSchema()` in each adapter's `options.go`):
  claude exposes `permission_mode` (enum), `bypass_permissions` (bool),
  `remote_control` (bool), `agent` (string, agent-list source),
  `allowed_tools` / `disallowed_tools` (string lists), and
  `append_system_prompt` (text); codex exposes `permission_mode` (enum:
  `read-only`/`workspace-write`/`danger-full-access`/`approve-for-me`) and
  `app_server` (bool); opencode exposes a
  single `permission` field (YAML map).
- **Opencode's `permission` field** is the one `OptionYAMLMap` field in the
  registry today — it renders as a YAML textarea (`rows="4"`, monospace) so
  the nested `{tool: {pattern: verdict}}` shape from
  [Opencode option reference](#opencode-option-reference) can be edited
  directly; `ApplyHarnessOptions` unmarshals it as YAML on submit and only
  sets the key when the parsed map is non-empty.
- **Model input.** The `model` field on every scope (`fModel()` /
  `KindDatalist` in `internal/web/schema/registry.go`) is a free-text input
  backed by a `<datalist>` that leo refreshes via an out-of-band htmx swap
  whenever the harness dropdown changes (`harnessPartialData.ModelOpts` in
  `handleHarnessOptionsPartial`). `schema.ModelSuggestions` only populates
  that datalist for `claude`, straight from `claude.SuggestedModels()` —
  codex and opencode have no suggestion list, so their inputs instead show a
  placeholder format hint from `schema.ModelPlaceholder` ("e.g.
  gpt-5.3-codex" for codex, "provider/model, e.g.
  anthropic/claude-sonnet-5" for opencode). A stale datalist is harmless
  either way: whatever is typed is only ever accepted after the resolved
  harness's `ValidateModel` passes on save (see
  [Validation behavior](#validation-behavior)).
- **Inherited-value placeholders.** When a scope's resolved harness matches
  `defaults.harness`, each option control shows the corresponding
  `defaults.harness_options` value as a grayed-out placeholder/inherit-label
  (`inherit (<value>)` for selects, `inherit: <value>` for text/textarea
  inputs) rather than a stored value — mirroring the same-harness-only
  merge rule in [Merge rules](#merge-rules). `handleHarnessOptionsPartial`
  recomputes this placeholder set against the *newly selected* harness on
  every dropdown change, not the stored one, so switching a scope onto the
  defaults harness lights placeholders up and switching away drops them.
  The defaults form itself never shows inherited placeholders — it has no
  higher scope to inherit from.
- **Validation on save.** Every config-saving handler funnels through
  `validateAndSave` (`internal/web/handlers.go`), which calls the same
  `Config.Validate()` the CLI and daemon boot use — adapter `DecodeOptions`,
  `ValidateModel`, kind/channel support checks, cron syntax, and everything
  else in [Validation behavior](#validation-behavior) — before writing
  anything to disk. A rejected save never reaches `leo.yaml`; the error
  message (adapter-produced, field-named) is surfaced back to the form as a
  flash message instead.
- **Harness visibility elsewhere.** Template and task list pages
  show a harness column/badge per row (dimmed when the value is inherited
  rather than set on that scope), so the resolved harness is visible
  without opening each form.
