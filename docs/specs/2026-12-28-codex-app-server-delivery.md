# Codex delivery over the app-server socket

Status: draft, awaiting approval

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
   MCP config stay separate per agent.
2. **Settings go on the server.** Sandbox, approval policy, model, MCP servers
   and writable roots are passed to the app-server. As TUI flags, MCP overrides
   are silently ignored and permission flags fail on resume.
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

## Must be proven first

The build starts with these, and stops for a redesign if one fails:

- MCP, sandbox and approval settings take effect when given to the app-server.
- Leo can subscribe in time to capture the reply to a fresh TUI's first message.
- `/clear` is tracked like `/new`.
- Leo's hooks are trusted on this path without a prompt in the TUI.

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
