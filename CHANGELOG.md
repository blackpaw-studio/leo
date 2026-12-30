# Changelog

All notable user-visible changes to Leo are documented here.

## [Unreleased]

### Fixed

- **Codex app-server logs no longer draw over the TUI.** With `app_server: true`,
  the server's output goes to a private, size-capped log under
  `state/codex/logs/`, named in the daemon log when the server fails.

- **Codex app-server agents resume with the template's permissions.** A resumed
  conversation kept the sandbox, network access, writable directories and
  approval policy it was saved with, which could be looser than the template's.
  It now gets the template's, as without `app_server`, or codex runs without
  the app-server if it cannot. A launch that forks a conversation also runs
  without it until the next restart. A conversation saved in another workspace,
  as after `leo agent move`, now runs in the agent's current one.

- **Codex app-server agents resume on the template's model.** A resumed
  conversation kept the model it was saved with; it now takes the configured
  one, as it does without `app_server`.

### Changed

- **A blocking `leo_chat_ask` answer is also delivered as a chat turn.** The
  answer is injected as a `[Leo Chat]` message replying to the ask, with a note
  that it duplicates the tool result so the agent does not act twice; its
  reply is not captured into the thread. It does **not** unlock an action
  Claude Code's auto mode denied: the classifier never trusts turns a plugin
  delivers (an earlier note here said it did). Approve those from a denied-action
  card instead (below). The `leo_chat_ask` description and the duplicate note
  say so; agents running a pre-update `leo mcp` must be relaunched to see them.

### Added

- **Codex agents can take messages over codex's app-server socket.** Set
  `harness_options.app_server: true` on a codex scope (default off, needs codex
  0.180.0 or newer, applies at the agent's next restart). Drafts in the composer
  are left alone, a message sent mid-turn joins the turn, and Leo Chat captures
  replies. Codex marks the app-server as experimental; when it cannot be used,
  the agent runs as before and the daemon log says why. A message that may have
  arrived is reported as unconfirmed (`504 delivery_unknown` over HTTP) instead of
  being pasted again. With `permission_mode: approve-for-me`, the preset stays in
  force after `/new` and `/clear`; without `app_server`, a new conversation takes
  any defaults set in `~/.codex/config.toml`. See
  [App-server mode](docs/configuration/harnesses.md#app-server-mode).

- **Approve an auto-mode-denied action from Leo Chat.** When Claude Code's
  classifier denies a supervised agent's tool call, a card shows the exact
  call (tool, whole input, the classifier's reason) with Approve / Deny.
  Approve lets that exact call run once within 30 minutes, through a new
  `PreToolUse` hook (`leo dispatch preapprove`) that fails closed. Only an
  operator-authenticated answer can approve: over TCP, or on the unix socket
  with `Authorization: Bearer` set to a paired device's token or the operator
  token (an invalid one is `401`; no header is `403`). `POST /api/v1/pair` is
  now served on the socket too, so the Mac app can pair without TCP. `chat.approve_denied_actions` (default on) switches it; the hook is
  installed at agent launch, so relaunch agents after changing it. See
  [Denied actions](docs/configuration/chat.md#denied-actions).

- **Turn snapshots: see, undo and redo what a turn changed.** For the last 10
  turns of each `claude`, `codex` and `opencode` agent working in a git
  repository, the daemon records the files before and after.
  - `GET /api/v1/agents/{name}/turns` lists them, with
    `/turns/{seq}/diff`, `/undo` and `/redo` beside it, on the web API and the
    socket. `agent_turns_changed` events say when to refetch, and the
    capability is `turn_snapshots`.
  - Undo and redo change files only, never `HEAD`, commits or the index. They
    refuse, touching nothing, when a file changed since the turn.
  - Stored in the repository's own refs under `refs/leo/turns/`.
  - On by default; `turn_snapshots: false` on `defaults` or a template turns it
    off. See `docs/configuration/turn-snapshots.md`.
- **Stall notice.** A dispatch whose open turn goes quiet past the stalled
  thresholds (10 minutes, or 2 hours with a tool open, background work pending
  or `waiting`) sends its caller one notice per stall episode (when notify is
  on and no `leo_wait` covers it), pointing at `leo_send_dispatch` /
  `leo_cancel`. Runs blocked on an approval never stall, and the clock restarts
  when the request clears. It changes no run state.
- **Templates can pick a delegation profile.** Set
  `templates.<t>.delegation_profile` and an agent from that template routes
  `leo_dispatch(role: …)` through that profile, and so does every dispatch
  nested under it, whatever template each runs on.
  - `delegation.active_profile` stays the default.
  - Roles the template profile doesn't map fall back to the default.
  - The profile is recorded on each dispatch, so a tree keeps it across config
    changes and restarts.
  - `leo_delegation` and `/api/delegation[/resolve]` accept the caller through
    `from` and `parent_dispatch_id`, and mark which roles fell back.
  - `leo delegation show|resolve|render` take `--template <t>`.
  - Renaming a profile rewrites the templates that reference it, and deleting a
    profile a template references is refused.
  - Dispatch records from explicit-template dispatches now carry `profile` too.
  - Agents still running a pre-update `leo mcp` must be relaunched before their
    template's profile takes effect.

- **Sections can hide stopped agents.** Sidebar sections take an optional
  `hide_stopped` boolean, always emitted (false included) on
  `GET`/`PUT /api/v1/sidebar/layout`, the 409 body and `sidebar_layout_changed`.
  A PUT that omits it keeps the stored value. Advertised by the
  `sidebar_hide_stopped` feature.

- **Persistent tasks can run inside an existing agent via `owner:`.** A
  `runtime: persistent` task with `owner: <agent>` and no `template:` delivers
  into that agent's queue, resuming it if it is stopped and failing (never
  spawning) if it does not exist. `leo validate` rejects an owner that
  contradicts `template:`, warns about task fields the owner agent overrides,
  and skips the channel-subset check. A failed owner-targeted firing posts a
  Leo Chat card when `notify_on_fail` is set.

- **Sidebar sections.** Each machine stores the user's named sidebar sections
  (`rows` or `tiles` density, ordered agent names) so Leo.app and the iOS app
  show the same layout: `GET`/`PUT /api/v1/sidebar/layout` (and
  `/sidebar/layout` on the socket), revision-checked with a `409` that carries
  the current layout, plus a `sidebar_layout_changed` event. Deleting an agent
  drops it from its section; renaming one keeps it there. Advertised as the
  `sidebar_layout` feature. See `docs/specs/2026-12-01-sidebar-layout.md`.
- **`leo agent shell [--] <name>`** opens a login shell in the agent's
  workspace, locally or over `--host` (`ssh -tt`), and exits with the shell's
  status. Unknown and moved agents are refused. Advertised as the
  `agent_shell` feature.

### Changed

- **A persistent task with `template:` plus a different `owner:` now fails
  validation.** Previously `owner` only chose the Leo Chat thread; on a
  persistent task it now must equal the template's name (or be removed).
- **A persistent task with `owner:` and no `template:` now runs in the owner
  agent** instead of an implicit agent named after the task. Restart the
  daemon after upgrading (`leo update` does) so it applies the new rule.

### Fixed

- **Leo's built-in MCP tools reject unknown arguments.** A misspelled or
  invented parameter (e.g. `leo_chat_history {"thread": "x"}`) used to be
  dropped silently and the call ran with defaults. It now returns a tool error
  naming the unknown key(s) and the accepted ones, and the advertised input
  schemas carry `additionalProperties: false`. Client tools relayed from apps
  (`browser_*`) keep their app-owned schemas and are not checked by Leo.
- **Managed installs now start with the web listener on.** The default
  `leo.yaml` created on a managed (Leo.app) first start had no `web:`
  section, so nothing listened on `127.0.0.1:8370` and every agent's `leo_*`
  tools and attention hooks failed with "connection refused". It now seeds
  `web: {enabled: true, bind: 127.0.0.1}`. Existing configs are not changed.

### Added

- **Managed installs default dispatch viewers to `window`.** On a Leo.app
  install (valid `state/managed.json`), an unset
  `defaults.dispatch.viewer.placement` is now `window` instead of `pane`.
  Explicit values, including one a follower pulls from its lead, still win;
  unmanaged installs are unchanged. The setting is also writable through the
  config API: `PUT /config/defaults` with
  `{"dispatch_viewer": {"placement": "pane|window|background"}}` (unknown
  values are 422; `null` clears it). `max_panes` and `main_pane_height` stay
  on `POST /dispatch/viewer/default`.

- **`fresh_session` for agent move and copy.** `leo agent move` and
  `leo agent copy` take `--fresh-session` (`fresh_session` in the HTTP body and
  the `leo_agent_move` / `leo_agent_copy` tools): the transcript check is
  skipped and the destination starts a new session, and a copy does not fork.
  Advertised as the `agent_move_fresh_session` feature. A fresh-session copy
  needs a destination on the same Leo version. See
  `docs/configuration/agent-move.md`.

- **Agent shells no longer inherit `TMUX`/`TMUX_PANE`.** A bare `tmux`
  command run by an agent can no longer reach leo's tmux server. This
  happened on 2026-11-04, when an agent's bare `tmux kill-server` restarted
  every agent. The harness process, hooks and MCP servers keep both
  variables. For codex this sets `shell_environment_policy.exclude` and
  replaces a user-set value for leo launches. A nested dispatch now finds
  its caller's pane through its parent dispatch. See
  `docs/configuration/harnesses.md`.

- **`released` turn outcome and release of waiting dispatches.** `leo_release`
  and `leo dispatch release` now accept a dispatch that is `waiting` on
  background work. An open turn that stopped with text before pausing finishes
  with that text; one that said nothing ends with the new turn outcome
  `released` (additive on `/api/v1` turn objects and wait entries; its
  notification status is `released`). No turn notification is sent for a
  release the caller asked for.
- **Waiting notice.** A dispatch that sits `waiting` with no hook activity for
  30 minutes sends its caller one notice per quiet stretch (when notify is on
  and no `leo_wait` covers it), naming what it waits on and pointing at
  `leo_release` / `leo_cancel`. It changes no run state.

- **Agent appearance (`agent_appearance`).** Agents can carry an optional emoji
  and a palette color (`red`, `orange`, `yellow`, `green`, `teal`, `blue`,
  `indigo`, `purple`, `pink`, `gray`), set by hand per agent (stored on its
  record in `state/agents.json`; a rename carries it, a delete drops it) or by
  ordered `appearance_rules` in `leo.yaml` that match on `name`,
  `environments`, `template` or `harness` with `is`, `contains`,
  `starts_with` or `glob`. Each value resolves independently: manual, else the
  first matching rule, else unset. Agents on `/state`, `/api/v1/state` and
  `agent_spawned` carry `appearance: {emoji?, color?, emoji_source?,
  color_source?}` (absent when nothing is set), and the new
  `agent_appearance_changed` event announces changes. New routes, on the
  socket and under `/api/v1` (operator or paired device):
  `GET`/`PUT /appearance/rules` (If-Match required; a bad rule is 400
  `invalid_appearance_rule` with its index and reason) and
  `PUT /agents/{name}/appearance` (`null` clears, absent is unchanged). A bad
  or malformed rule is a `leo validate` warning that never blocks startup,
  `leo run` or config writes; resolution skips it.
  See [Agent Appearance](docs/configuration/appearance.md).
- **`restoring` agent status on `/api/v1` (`agent_status_restoring`).** While the
  daemon is still restoring agents at boot, a stored agent that is neither live nor
  stopped now reports `status: "restoring"` (state snapshot, agent detail, and
  `agent_state_changed`/`agent_spawned` events) instead of `stopped`; it never carries
  `wake_on_message` and never appears once the daemon is ready. The capability is listed
  in the `/events` hello and `/api/v1/version`. Clients must treat an unknown status as
  `stopped`.
- **Client chat post (`can_post`).** An API client can now drop text into an
  agent's Leo Chat thread with no turn: `leo client add <name> --can-post <glob>`
  (repeatable; a client needs `--can-message` or `--can-post`, and the scopes are
  independent). `POST /web/agent/<target>/chat/post` with
  `Authorization: Bearer <client token>` and `{"from","text"}` answers
  `200 {"ok":true,"data":{"id"}}`; errors are 401 (bad token), 403 (target or path
  outside the scope), 400 (bad `from`, empty or oversized text) and 404 (unknown
  agent). It stores an outbound message and pushes it, and injects no turn.
  Messages gain a `sender` field (`client:<name>`, absent for agent messages;
  additive schema migration), and the push body is prefixed `<name>: `.
  See [API clients](docs/configuration/api-clients.md).
- **Client policies hot-reload.** Config reload (`leo service reload`) rebuilds
  the API client policies and swaps them into the running web server, and
  `leo client add` / `rm` reload a running daemon: a new client works, and a
  removed one gets 401, without a restart.
- **Machine stats (`machine_stats`).** `GET /machine` (socket) and
  `GET /api/v1/machine` (same auth as `/api/v1/state`) report CPU percent and
  cores, memory used/total, and disk used/total for the state dir. Sampled on
  request and cached for 1s, with no subprocesses; a section that can't be read
  is `null`. Advertised as the `machine_stats` feature on the events hello.
- **`leo dispatch prune [--dry-run] [--json]`.** Reclaims the disk held by
  worktrees of finished dispatches. It considers only terminal dispatches and
  applies the same safety rules as cleanup
  (never a dirty worktree, never commits only its own branch holds; plain
  `git worktree remove`; the `leo/*` branch is deleted only when merged
  elsewhere). A worktree checked out on another branch, or detached, is assessed
  on its own commits and changes rather than skipped as unverifiable, and that
  branch is never deleted. `--dry-run` lists every worktree with its action (`remove`,
  `keep:dirty`, `keep:unmerged`, `keep:unverifiable`, `keep:not-terminal`,
  `keep:deferred`, `missing-repo`, `stale-record`, `orphan`) and size, plus the reclaimable
  total. A terminal record whose worktree directory is already gone is a
  `stale-record`: a real run marks it removed, prunes git's registration, and
  deletes its merged branch. Directories with no record and dispatches whose
  repository is gone are reported, never deleted. See [the CLI reference](docs/cli/dispatch-prune.md).

### Changed

- The socket's `POST /config/reload` now runs the full config reload (client
  policies, OpenCode context, scheduler) instead of only the scheduler.
- **A missing transcript now fails a move or copy at request time.** An agent
  whose saved session transcript is gone (Claude Code deletes them after 30
  days) is refused with `409 session_missing` before any job is created, with a
  plain message that suggests a fresh session. Refused move and copy starts
  now carry the bare message in `message` / `error`, without the code prefix
  (the code stays in its own field).

### Fixed

- **Dispatches stuck `waiting` on a dead shell.** Any prune of the background
  tracker (task notification, a Stop that omits the task, `TaskStop`, or a
  `TaskStop`/`KillShell` that fails at run time because the task is gone) now
  re-derives the waiting turns and run status, so a run whose only pending
  shell is gone finishes instead of waiting forever. The
  send rejection on a waiting run now names `leo_release` / `leo_cancel`, and
  each tracker keep/prune decision logs one daemon-log line (ids and a fixed
  reason only).

- **Dispatch worktrees no longer leak.** Cleanup marked an interactive
  dispatch's worktree `kept` whenever its pane was alive or its liveness
  uncertain (nearly every turn end), `kept` was never re-evaluated, and
  release, close and release-on-finish killed the pane without re-running
  cleanup. Worktrees piled up (971, about 393 GB on one host). A cleanup
  postponed for a live pane is now `deferred` and retried on release, close,
  release-on-finish, pane kill, and daemon restart; `kept` records, including
  ones written by earlier versions, are re-checked against the disk. Run
  `leo dispatch prune --dry-run` to see what an existing install still holds.

- **A managed daemon survives a clean first start.** Leo.app registers the
  daemon before `leo setup` or the Claude CLI exist, and the daemon used to
  exit ("no leo.yaml found", then "claude not found"), deadlocking the app's
  Claude onboarding. With a valid `managed.json` the daemon now creates the
  default `~/.leo/leo.yaml` (0600, atomically, never overwriting), and a missing
  `claude` is no longer fatal in any mode: `/health` reports
  `claude: {found, path?}`, claude-harness spawns fail with `claude_not_found`
  (`claude CLI not found; install it from https://claude.com/claude-code`) and
  start working once it is installed, with no restart. Scheduled and
  persistent tasks fail per run with the same error. See
  [managed install](docs/configuration/managed-install.md#first-start).
- **`leo service handover --to-cli` recovers a half-finished `--to-app`.** When
  the app failed to write `managed.json` after a successful `--to-app`, there
  was no way back. With no marker and a `<plist>.handed-over` backup,
  `--to-cli --label <app label>` now restores and bootstraps the CLI job (no
  drain, no bootout). It fails `managed_job_loaded` if the app's job is still
  registered in launchd, `daemon_running` if a daemon holds `daemon.lock`, and
  reports `restored_without_marker`. `managed_stopped` is now always present in the
  JSON result.

### Changed

- **Restarts no longer kill agent sessions.** A daemon shutdown (SIGTERM,
  graceful restart, `handover`, launchd respawn) used to kill every agent's
  tmux session while an event stream (e.g. Leo.app) held the HTTP shutdown
  open. Sessions now always survive for the next daemon to adopt, and open
  streams end at once on shutdown. Only an explicit `leo service stop` /
  `stop --daemon` tears sessions down.
  **Linux:** the systemd unit now sets `KillMode=process`. The old default
  killed every session on restart. Re-run `leo service start --daemon` once
  to rewrite an existing unit.
- **One daemon per leo home.** The daemon takes a lock on
  `state/daemon.lock` before anything else. A second daemon exits with
  "another leo daemon owns …" instead of silently replacing the live one's
  socket.
- **Codex hook commands quote paths correctly.** Paths containing `'` no
  longer break the hook, and an old hook at a quoted path is replaced rather
  than duplicated.
- **Dispatches inherit their caller's environments.** A `leo_dispatch` (or
  consult) child used to run under its template's environments only, so a
  dispatch from an agent on another account ran on the default account. It
  now layers the caller's effective environments over the template's (the
  caller wins any key both set). Nested dispatches inherit from their parent
  run, and continuations keep the run's list. Interactive panes no longer pick
  up leo-injected keys from the caller's tmux session implicitly. To restore
  the old behavior for one call, pass `environments: []`.

### Added

- **Managed installs (Leo.app).** When the Leo Mac app bundles leo, it writes
  `~/.leo/state/managed.json` and leo defers to it:
  - The marker sets a stable `self_path`, which leo writes into hooks, MCP
    config and tmux bindings.
  - It sets a pinned `tmux_path`. leo keeps using the tmux copy whose version
    matches the running server and never kills the server to upgrade.
  - It can carry an `env` map that the daemon applies at startup.
  - The app owns the LaunchAgent.
  - `leo update` refuses and points at the app.
  - `leo service start|stop` refuse, and `restart` targets the app's label.

  Without a marker nothing changes. See
  `docs/configuration/managed-install.md`.
- **`leo service handover --to-app|--to-cli`** moves an existing CLI daemon
  under the app's LaunchAgent and back. It drains first, keeps agents' tmux
  sessions alive, and rolls back each step on failure.
- **JSON output for app integrations:** `leo pair --json`, `leo web enable
  [--bind] [--allow-host]`, and `leo service restart --json`. Every `--json`
  failure prints one `{error, message?}` object and exits non-zero.
- **Universal macOS binary.** Releases also publish
  `leo_<ver>_darwin_universal.tar.gz`.
- **Interactive dispatches survive a daemon restart.** `leo update`, `leo
  service restart` or a crash no longer cut off a working interactive
  dispatch: if its pane is still alive, the new daemon adopts it under the
  same run id and turn, and its result reaches the caller as usual. A run
  that doesn't reattach within `defaults.dispatch.adopt_timeout` (default
  2m), or whose pane is gone, closes as `daemon restarted`, as before.
  Graceful restart lists running dispatches next to busy agents and doesn't
  pause them.
- **AskUserQuestion in Leo Chat.** A supervised Claude agent's
  `AskUserQuestion` used to appear as a generic Allow/Deny card around clipped
  JSON. It is now one questions card for all the questions (a new `questions`
  input with option descriptions), answered per question from chat; the
  answers go back to Claude, which skips its terminal dialog. A new
  `POST /api/v1/chat/{agent}/messages/{id}/dismiss` closes a card without
  answering, and a dismissal, timeout or terminal answer leaves Claude's own
  dialog standing, never a denial. The card pushes once as an ordinary chat
  alert. The observe hello advertises `chat.questions`. See
  [Questions cards](docs/configuration/chat.md#questions-cards).

- **Graceful daemon restart.** `leo service restart` and `leo update` check
  for agents that are mid-turn and offer to let them pause first
  (`N agents are working (...). Graceful restart? [Y/n]`). Busy agents get an
  urgent message to save their work and end their turn; the restart waits
  until they are idle (up to `--drain-timeout`, default 10m), and the new
  daemon tells them to resume. Cron firings due during the drain are deferred,
  not dropped. `--graceful` / `--no-graceful` answer the prompt in advance,
  and `--force` restarts anyway at the timeout. Unattended runs without a flag
  restart at once, as before; an unattended `leo update` with an explicit flag
  now counts as consent to restart. The web UI's restart button always drains
  (`--graceful --force`). A daemon older than this release restarts at once
  with a warning.
- **Per-dispatch `environments`.** `leo_dispatch`, `leo dispatch --environment`
  and `POST /api/dispatch` accept an ordered environment list that replaces
  the inherited one. `/api/v1` dispatches report `environments` and
  `environments_source`.

### Security

- **Env values no longer travel to agents through listings.** `leo_list_agents`
  returned each agent's full env map verbatim, and `leo_list_templates` dumped
  every template's config wholesale, so a routine listing call deposited live
  credentials (1Password service-account tokens and friends) into the calling
  agent's context and transcript. `GET /task/list` had the same problem. Agent
  records now carry no env at all; template and task listings carry `env_keys`
  (key names only). `leo template show` and `leo run --dry-run` mask
  credential-looking values.
- **Agent env is no longer part of the tmux start command.** It travels as
  `new-session -e KEY=VALUE` instead of shell exports, so credentials stop
  being readable for the life of a session via
  `tmux list-panes -F '#{pane_start_command}'`.
- **Agents get their own, less privileged token.** `LEO_API_TOKEN` was the
  operator's `api.token`, which `/login` accepts and which reached the config
  editor (where template env renders in full). Agents and scheduled tasks now
  get `agent.token`, accepted only on `/api/*` and the agent-messaging routes.

  None of this isolates agents from each other — they run as your user and can
  read `leo.yaml` directly. It removes the incidental copies and bounds what a
  leaked token is worth. Consider rotating any credential that has been in
  agent env.

### Changed

- **Persistent-task agents are covered by a daemon-restart regression test.**
  An e2e now SIGKILLs the daemon (as `leo update` does) after a
  `runtime: persistent` task spawned its agent and checks the restarted daemon
  adopts the live tmux session, with an unchanged pane pid, instead of
  relaunching it.
- **Dispatches are interactive by default.** An omitted `mode` on
  `leo_dispatch`, `POST /api/dispatch`, and `leo dispatch run` now resolves to
  `interactive` for every role (the daemon resolves it in one place); pass
  `mode: headless` to opt out. When interactive is impossible (opencode
  template, no tmux, no interactive runtime) an omitted mode falls back to
  headless and the start reply says why. `leo_consult` stays headless.
- **BREAKING: the codex harness option `sandbox` is now `permission_mode`.**
  Configs carrying `harness_options.sandbox` under a codex-harness scope fail
  validation with an explicit "renamed to" error — and because validation runs
  on every config load, that takes down the CLI *and* the daemon until the key
  is renamed. There is no automatic migration. Rename it before upgrading:

  ```yaml
  templates:
    codex:
      harness: codex
      harness_options:
        sandbox: workspace-write        # old
        permission_mode: workspace-write  # new
  ```

  The three existing values (`read-only`, `workspace-write`,
  `danger-full-access`) are unchanged and still passed as `--sandbox`. The key
  was renamed because the new fourth value is not a sandbox setting — see
  Added, below.
- **tmux 3.2+ is now required** (it added `-e` on `new-session`). `leo setup`
  refuses to complete and `leo validate` reports an error on older versions,
  instead of letting every agent spawn fail silently in the restart loop.
  Spawn failures now also surface tmux's own stderr rather than a bare
  `exit status 1`.
- A `PATH` key in a task's or template's `env:` is now dropped with a warning.
  It never took effect — leo exports the daemon's PATH into the session after
  it — so this only makes the existing behaviour visible.
- `GET /api/template/list` returns a sorted array of trimmed records rather
  than the raw templates map, and `GET /task/list` returns a trimmed
  projection. Neither includes env values.

### Added

- **`release_on_finish` for interactive dispatches.** Read-only dispatches no
  longer sit idle in their pane for an hour after answering. With
  `release_on_finish` (`leo_dispatch`, `POST /api/dispatch`, `leo dispatch run
  --release-on-finish[=false]`) the run is released, as by `leo_release`, once
  its first turn finishes and the result has reached the caller: the inline
  completion notification was delivered, or `leo_wait` returned it and its
  response was written. A result truncated at the inline (8 KiB) or `leo_wait`
  (32 KiB) cap does not release, and `leo_dispatch_output` never does. Never on
  interrupted, lost, rejected or `needs_input` turns, or while a follow-up is queued. It defaults on for the `explore`,
  `plan`, `review` and `review.*` roles and off for `implement`, `implement.hard` and
  role-less template dispatches; an explicit value always wins. A later
  `leo_send_dispatch` to a released run fails with a clear error. The record
  shows `release_on_finish` and, for a run that closed this way,
  `released_on_finish`. See `docs/configuration/dispatches.md`.
- **Delegation profiles.** Configure stable work roles with `use_for` guidance
  and route them through an active profile to templates, models, and
  harness-specific effort. `leo_dispatch`, `/api/dispatch`, and `leo dispatch
  run` can resolve a role; the CLI, MCP `leo_delegation` tool, and web UI can
  inspect and manage the active policy.

- **Delegation on/off switch.** `delegation.enabled` (default on when omitted)
  turns delegation off without losing profiles or roles. Toggle it with
  `leo delegation enable|disable` or the switch on the web Delegation page.
  While it is off, role dispatches fail with a clear error, template
  dispatches still work, and managed agents get no roles block. The OpenCode
  `AGENTS.md` block refreshes on reload; running Claude and Codex agents keep
  their current prompt until they restart.

- **`permission_mode: approve-for-me` for the codex harness.** Codex's
  `--approve-for-me` preset: it implies the `workspace-write` sandbox, sets
  approval policy `on-request`, and routes each escalation to codex's
  *automatic* approval reviewer rather than to a human — so leo drops its usual
  `-a never` pinning for this value only. It stays safe unattended: a denied
  escalation comes back to the model as a developer message and the turn ends
  with the agent asking in-band, rather than raising a blocking TUI modal that
  could strand the readiness probe. The reviewer is a model making a judgement
  call, so it is a weaker boundary than a sandbox — prefer `workspace-write`
  unless an agent genuinely needs to escalate.
- **PR prerelease builds.** Every PR from this repo now produces a
  cosign-signed installable binary as a workflow artifact. Install with
  `leo update --pr <n>` for the latest passing run on a PR, or
  `leo update --version pr-<n>-<sha>` to pin to a specific build. A
  sticky PR comment shows both forms plus a `gh run download` fallback.
  Artifacts are retained for 14 days; releases page is untouched.

### Fixed

- **Questions cards no longer expire after two minutes.** An `AskUserQuestion`
  card used the `chat.permission_timeout` wait (120s by default), too short to
  answer from a phone. It now has its own `chat.question_timeout`, defaulting
  to and capped at `1h` (the hook's ceiling); Allow/Deny permission prompts
  keep `chat.permission_timeout`. See
  [Questions cards](docs/configuration/chat.md#questions-cards).
- **Persistent codex and opencode tasks no longer fail every run.** Only
  claude reported a finished turn, so a codex or opencode persistent task
  waited out its `timeout` even when the agent answered in seconds, recorded
  a failure, and then sent Escape and Ctrl-C into the idle pane, which exited
  the agent until the supervisor restarted it. The daemon now completes a
  firing from the agent's own turn hooks: codex's existing hooks, and a new
  leo plugin for opencode loaded through `OPENCODE_CONFIG_CONTENT`. It binds
  the turn whose submitted prompt matches the firing and finishes on that
  turn's end, so success is recorded and `notify_on_fail` stays quiet. An
  interrupted turn fails the firing as `interrupted` right away, and an
  opencode turn that ended on a provider error fails it as `turn failed`.
  Completion needs the web listener (`web.enabled`, the default).

- **Headless dispatch continuations no longer report `delivered` before the
  process starts.** `leo_send_dispatch` on a finished headless dispatch
  returned `delivered` (and recorded the turn as delivered) before
  `cmd.Start()` ran, so a harness that failed to launch was reported as
  delivered while the run quietly failed. The send now returns as soon as the
  process has started (not when it finishes): `delivered` means the process is
  running, and a start failure is
  returned as an error (the turn settles as undelivered and the dispatch stays
  resumable). Continuations that queue for a slot are unchanged: they report
  `queued` and flip to delivered when they launch.

- **Follow-ups to an idle Codex dispatch in a narrow pane are no longer
  rejected.** Codex cuts its "Ask Codex to do anything" placeholder short at
  the pane's edge, and `leo_send_dispatch` read the cut-off text as a draft,
  refusing every send with `composer unknown`. A screen with no composer on
  it no longer reads as `composer busy` because the transcript mentions
  "running" or "working"; it is `composer unknown`. Every rejection now names
  the pane, its tty and where it is now (`composer busy: pane %2 (tty
  /dev/ttys055) in caller:1`), so a moved pane is easy to find.

- **Nested dispatches now wake their parent when they finish.** A dispatch that
  called `leo_dispatch` and ended its turn to await the child's completion
  notification sat idle forever: the child's caller is a dispatch with no agent
  name, its pane's process name is not reliably the harness, so the caller
  harness resolved empty and the notification was suppressed. The daemon now
  takes the harness from the parent dispatch's record (when the parent owns the
  calling pane).

- **Unknown web/API routes now return 404 instead of a misleading 405.** The
  dashboard redirect was registered as `GET /`, which under Go's ServeMux is a
  *prefix* pattern matching every path — so a POST to a route that did not
  exist came back as `405 Method Not Allowed, Allow: GET`, reading as "right
  path, wrong method" and sending at least one API client's debugging in the
  wrong direction for days. Wrong-method calls on routes that *do* exist were
  meanwhile flattened into a bogus 404. Both now report accurately, with a
  correct `Allow` header on real 405s. Unauthenticated callers still cannot
  tell an unknown path from a real one.

## [0.4.1] — 2026-04-20

### Removed

- Unused `prereq.FindExistingWorkspaces` helper and its tests. The
  function stat'd every subdirectory of `$HOME` looking for `leo.yaml`,
  which would have triggered macOS TCC prompts for `~/Documents`,
  `~/Downloads`, `~/Music`, and `~/Photos` if it had ever been wired up.

## [0.4.0] — 2026-04-20

### Added

- **tmux: dedicated `-L leo` socket, `display-popup` overlay when attaching
  from inside tmux, `--cc` control-mode flag for iTerm2/WezTerm, and
  interactive session picker.** (#64)
- `CODE_OF_CONDUCT.md` and pre-release docs / release-hygiene polish. (#69)

### Changed

- **Pre-release security hardening across install, daemon, web, and MCP**:
  `install.sh` verifies cosign signatures opportunistically when `cosign`
  is available, web and daemon auth paths tightened, MCP surface locked
  down. (#67)
- Go correctness pass from pre-release review: `sync/atomic.Bool` for
  restart state, `context.Context` threaded through `daemon.Send` and the
  validation pipeline, `errors.Is(err, http.ErrServerClosed)` for clean
  shutdown detection, and propagated `os.Remove` errors instead of silent
  failures. (#68)

### Fixed

- **MCP client now sends `Authorization: Bearer` header to the daemon;
  `leo service` injects `LEO_API_TOKEN` into supervised processes.** (#65)

## [0.3.2] — 2026-04-18

### Added
- Process cards in the web UI now have a **Restart** button next to Interrupt, which kills the tmux session so the supervisor auto-restarts the process.

### Fixed
- `leo setup` no longer drops the top-level `web`, `client`, and `templates` sections when re-run against an existing config. `buildConfig` now preserves all config sections alongside `defaults`, `processes`, and `tasks`.

## [0.3.1] — 2026-04-18

### Fixed
- `leo update` no longer fails with `parsing certificate: no PEM block found` against releases whose `checksums.txt.pem` is base64-wrapped (as emitted by GoReleaser v2). `parseLeafCertificate` now transparently base64-decodes the artifact when it has no PEM header.

## [0.3.0] — 2026-04-18

### Changed

- **`prompt` package gained `PromptNonEmpty`**, a retry helper that
  returns `io.EOF` instead of looping forever when stdin closes. The
  client-setup wizard uses it for required host fields so piped or
  exhausted input aborts cleanly instead of hanging the process.
- **`buildClientConfig` is now a pure function.** The "replace default
  host?" prompt moved to `runClientSetup` via a new `resolveDefaultHost`
  helper, and the builder takes the resolved default as a plain string —
  making the builder trivially testable and the call graph obvious.
- **Fresh client installs no longer emit empty `processes: {}` /
  `tasks: {}` keys in `leo.yaml`.** Nil maps stay nil so the generated
  file is truly minimal.
- `promptSetupMode` returns `bool` (`isClient`) instead of
  `"client"`/`"server"`. Internal refactor only.

### Added

- **`leo setup` now supports client-mode installs.** The wizard asks
  whether Leo will run on this machine (server) or drive a remote host
  over SSH (client). The client path collects a nickname, SSH target,
  optional port, and optional remote `leo` binary path, optionally tests
  SSH connectivity, and writes a `client:` section to `~/.leo/leo.yaml`
  — no workspace, `USER.md`, `CLAUDE.md`, skills, or daemon install.
  Re-running setup on a client auto-detects client mode from the
  existing config.

### Fixed

- **Client setup no longer aliases map state back into the loaded config.**
  `buildClientConfig` now deep-copies `Processes`, `Tasks`, `Templates`,
  and `Client.Hosts` via `maps.Clone` before mutating, so a re-entered
  setup session cannot silently modify the in-memory config.
- **Client-mode detection aligned with `Config.IsClientOnly()`**; a config
  with hosts plus tasks or templates (but no processes) no longer defaults
  the setup prompt to client.
- **SSH connectivity test now runs with `BatchMode=yes` and
  `ConnectTimeout=8`** so the probe fails fast instead of blocking on
  host-key confirmation, password, or 2FA prompts.
- **Non-numeric `-p` port values in an existing client config are warned
  about and ignored** instead of being silently coerced to 0.

## [0.2.2] — 2026-04-18

### Fixed

- **`leo setup` re-prompted for user profile when `USER.md` used custom
  headers.** The setup wizard parsed existing `USER.md` files by matching
  exact template headers (`## Name`, `## Role`, …); files with any other
  structure parsed as empty, so setup silently re-prompted for every field
  and then overwrote the existing file on save. Setup now detects `USER.md`
  by file existence and preserves custom-format files when the user
  declines to update.

## [0.2.1] — 2026-04-18

### Fixed

- **Daemon state drift on macOS.** `leo status`, `leo service remove`, and
  `leo service restart` now treat `launchctl` as the source of truth for
  daemon state rather than the plist file on disk. This fixes contradictory
  output when a launchd service was still registered after its plist had
  been removed (previously `leo status` would report "Service: running"
  alongside "Daemon: not installed"). (#61)

## [0.2.0] — 2026-04-18

### Added

- **Web UI authentication.** The browser UI is now gated by a session cookie
  (login form) and `/api/*` accepts a bearer token. Binds remain loopback by
  default; to expose the UI on a LAN address set `web.bind` and populate
  `web.allowed_hosts`. Host/Origin pinning blocks DNS-rebinding and
  cross-origin POSTs. (#46, #60)
- **Cosign-verified updates.** `leo update` now verifies the keyless Sigstore
  signature on `checksums.txt` before trusting it, pinning the issuing
  identity to the release workflow's GitHub OIDC token. (#47)
- **Supervisor crash-loop diagnostics.** When a supervised process exits
  abnormally, Leo captures the exit signal and the tail of stderr and
  surfaces it in `leo status` and logs, instead of silently restarting.
  Backoff now resets after 10 minutes of healthy uptime. (#59)
- **Size-based log rotation** for `service.log` via lumberjack — no more
  unbounded growth. (#58)
- **CLI UX overhaul.** `--version` flag, richer `Long` and `Example`
  sections on every command, `--json` output on `process`, `task`,
  `template`, `session`, `config`, `validate`, `run`, and `status`,
  confirm-on-remove for destructive commands, flag-first `task add`,
  non-TTY safety for `agent`, and shell completion. (#50–#55)
- **Homebrew formula auto-publish** on release (blackpaw-studio/homebrew-tap). (#41)
- **Homebrew-aware `leo update`** — detects brew installs and delegates to
  `brew upgrade` instead of overwriting the brew-managed binary. Service
  workspaces also auto-sync on start. (#43)
- **Agent spawn collision prompt** when a new agent's workspace would clash
  with an existing owner/repo checkout. (#48)
- **Recommended tmux config** documentation and an Example Usage guide. (#42, #56)

### Fixed

- Supervisor no longer double-prefixes tmux session names with `leo-`. (#57)
- Supervisor validates env keys and the web port before shell interpolation,
  so malformed config can't inject into the launch command. (#44)

### Security

- `add_dirs` paths are validated, gosec is SHA-pinned in CI, and the
  `install.sh` bootstrap script ships with a published SHA-256 checksum
  as a release asset. (#45)
- All third-party GitHub Actions in the release workflow are pinned by
  commit SHA.

### Docs

- README revamped for scannability; CLI reference synced with the UX
  overhaul; stale "no built-in auth" warnings removed now that web auth
  ships by default.
- The `go install` path is now `github.com/blackpaw-studio/leo/cmd/leo@latest`
  (the previous path pointed at the repo root, which has no `main` package).

## [0.1.0] — 2026-04-16

Initial public release.

[Unreleased]: https://github.com/blackpaw-studio/leo/compare/v0.4.1...HEAD
[0.4.1]: https://github.com/blackpaw-studio/leo/compare/v0.4.0...v0.4.1
[0.4.0]: https://github.com/blackpaw-studio/leo/compare/v0.3.2...v0.4.0
[0.3.2]: https://github.com/blackpaw-studio/leo/compare/v0.3.1...v0.3.2
[0.3.1]: https://github.com/blackpaw-studio/leo/compare/v0.3.0...v0.3.1
[0.3.0]: https://github.com/blackpaw-studio/leo/compare/v0.2.2...v0.3.0
[0.2.2]: https://github.com/blackpaw-studio/leo/compare/v0.2.1...v0.2.2
[0.2.1]: https://github.com/blackpaw-studio/leo/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/blackpaw-studio/leo/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/blackpaw-studio/leo/releases/tag/v0.1.0
