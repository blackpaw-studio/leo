# Codex delivery over the app-server socket

Status: approved 2026-12-28; refined the same day after the second live check

## Problem

Leo delivers messages to codex agents by pasting into the TUI. From the code, a
half-typed draft is probably damaged, nothing checks whether codex is busy, and
Leo Chat does not capture codex replies (codex must call `leo_chat_post`).

## Goal

Leo Chat and `leo_send_message` reach a supervised codex agent over its
app-server socket. The TUI stays in tmux as the view. Drafts survive, messages
sent mid-turn steer the turn, and replies show up in Leo Chat automatically.

## Evidence

A live spike on codex 0.180.0 (2026-12-28) confirmed: injection into idle, busy
and never-used TUIs; drafts intact; final reply text and turn end readable from
the socket; hooks firing once per turn; approvals still answerable in the TUI
while a second client is attached; TUI reconnecting after a server crash.

## Design

1. **One app-server per agent.** The tmux pane runs a small Leo wrapper that
   starts `codex app-server --listen unix://<socket>`, then the TUI with
   `--remote`. It exits when the TUI exits and takes the server with it. The
   server therefore survives a Leo daemon restart, and hook environment, cwd and
   MCP config stay separate per agent. The server's stdout and stderr go to a
   size-capped log per launch in `state/codex/logs/`, never to the pane (they
   would be drawn over the TUI) or the service log. So do the wrapper's own
   messages while the TUI is on screen.
2. **Settings go on the server.** Sandbox, approval policy, model, MCP servers
   and writable roots are passed to the app-server. As TUI flags, MCP overrides
   are silently ignored and permission flags fail on resume. `approve-for-me`
   becomes `sandbox_mode="workspace-write"`, `approval_policy="on-request"` and
   `approvals_reviewer="auto_review"`. As server settings these stay in force
   after `/new` and `/clear`, where codex on its own takes any defaults set in
   `config.toml`. Accepted by the owner on 2026-12-29.
   A resumed thread ignores the server's settings in favor of its saved ones,
   and whoever resumes it first decides them: later `thread/resume` calls, the
   TUI's flags included, change nothing. So the wrapper resumes the thread with
   the launch's model, approval policy, sandbox, reviewer and cwd before publishing
   the status the daemon waits for, and before starting the TUI. It also
   replaces the runtime workspace roots, or a saved writable root survives, and
   asks the server for its default sandbox (on an ephemeral thread) when the
   launch names none. If that fails, codex runs directly. This matches what
   `codex resume` does without the app-server.
3. **Sending uses `turn/start`.** It starts a turn when idle and steers when
   busy, so there is no busy check to race with.
4. **Thread tracking.** Leo follows the TUI's current thread through
   `thread/started`, ignoring ephemeral threads, and updates the stored session
   id. This covers `/new`.
5. **Reply capture.** Leo subscribes with `thread/resume` and turns the final
   answer of a chat-originated turn into a Leo Chat reply, following the same
   rules as claude, including no duplicate when the agent used `leo_chat_post`.
6. **Fallback.** Leo pastes only when it knows nothing was sent (no socket, or
   connecting failed). If the connection drops after sending, it reports
   delivery as unknown and does not paste, to avoid duplicates.
7. **Rollout.** Opt-in through a codex `harness_options` setting, default off,
   because the app-server is experimental. A codex version without support runs
   as it does today and logs why.

## Live check results (codex 0.180.0)

All four items that had to be proven first passed. Details the build relies on:

- **Settings:** `-c` on `codex app-server` applies sandbox, approval policy,
  model, effort, developer instructions, writable roots, shell environment and
  MCP servers, beats `config.toml`, and holds after a restart plus `resume`.
  Correction: a resumed thread keeps its saved model, effort, approval policy,
  sandbox and reviewer. `thread/resume` with `model`, `approvalPolicy`,
  `sandbox`, `approvalsReviewer` and `runtimeWorkspaceRoots` replaces them, as
  `codex resume`'s flags do. It keeps its saved cwd too, which `cwd` in that
  first call replaces; the TUI's `-C` cannot. `config` writable roots in that call, and
  `thread/settings/update`, do not remove a saved root.
- **cwd:** threads take the server process's cwd. Start the server in the
  workspace and also pass `-C` to the TUI.
- **First reply:** `thread/resume` fails with "no rollout found" until the first
  turn exists. Retry it briefly after `turn/start`, or after
  `thread/status/changed` = active for a typed message. Then read the reply on
  `turn/completed` with `thread/turns/list {itemsView: "full"}`.
- **Current thread:** follow non-ephemeral `thread/started` (`/new`, `/clear`)
  and `status: active` (`/resume`). Persist the id; `thread/loaded/list` cannot
  say which thread is on screen.
- **Dropped connection:** codex does not deduplicate. Always send a
  `clientUserMessageId`, and after a drop look it up with `thread/items/list`
  (`userMessage.clientId`) before reporting delivery as unknown. Never resend
  blindly.
- **Shutdown:** `/quit` leaves the server running, and SIGTERM mid-turn waits for
  the turn. The wrapper sends SIGTERM, waits a short grace period, sends SIGTERM
  again, then SIGKILL.
- **Hooks:** Leo's current install and trust method works without a prompt.

## Known limitation

After `/resume` to an older thread in the TUI, codex announces nothing until that
thread's next turn. A Leo message sent in that window goes to the previous
thread, where it is not visible in the TUI. Document it; revisit if codex adds
a signal.

## Out of scope

- `leo_dispatch` codex runs, which use a separate paste path.
- Answering codex approvals from Leo Chat.
- Images or files as codex input.

## Done when

- With a draft in the composer, a Leo Chat message arrives and the draft is intact.
- A message sent mid-turn is seen in that turn.
- The reply appears in Leo Chat once, without the agent calling `leo_chat_post`.
- After `/new`, the next message lands in the new thread.
- After a Leo daemon restart, messages still arrive over the socket.
- With the setting off, codex agents behave exactly as before.
