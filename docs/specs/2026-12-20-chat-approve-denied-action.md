# Approve an auto-mode-denied action from Leo Chat

## Problem
Claude Code's auto-mode classifier sometimes denies an agent's tool call (seen: bkwaterfront's
`git push origin main`, `[Destructive or Unwanted Actions]`). An approval sent from Leo Chat
doesn't unlock it. Claude Code labels any plugin-delivered turn `turnOrigin: system`, even with
`asUser: true`, and the classifier only trusts turns a person typed. #378 (v0.100.0) assumed
otherwise, so for gated actions it adds nothing. Evan has to type into the pane himself.

## Findings (spike, Claude Code 2.1.353, `--permission-mode auto`)
- A classifier denial fires a `PermissionDenied` hook carrying `tool_name`, `tool_input`,
  `tool_use_id` and `reason`. `PermissionRequest` fires only after 3 consecutive blocks.
- A `PreToolUse` hook that returns `permissionDecision: "allow"` skips the classifier for that
  call. Control check: with the allow removed, the same call was denied.
- Faking typed input (tmux keystrokes) is rejected by design. It would defeat the
  classifier's provenance check.

## Goal
When the classifier denies an agent's tool call, Evan gets a Leo Chat card showing the exact
action. Approving it lets that exact action run once, through official hooks.

## Behavior
1. **Card on denial.** Leo's existing `PermissionDenied` hook (installed for claude agents in
   `internal/harness/claude/settings.go`) reports the denial to the daemon. The daemon posts a
   Leo Chat card in the agent's thread. The card shows the agent, the tool, the exact input
   (the full command for Bash, otherwise the canonical JSON of `tool_input`), the classifier's
   reason, and Approve / Deny buttons. The hook returns right away and never blocks the agent.
2. **Dedupe.** A second denial of the same agent, tool and input while a card is open doesn't
   post another card.
3. **Approve.** Leo records a one-shot grant: agent, tool name, and the exact canonical
   `tool_input`. Then it injects a turn: `[Leo Chat] Approved: <tool> <input>. Run it again
   now, exactly as written.`
4. **Allow.** Leo's `PreToolUse` hook asks the daemon whether a live grant exactly matches this
   agent, tool and input. Exact means the canonical `tool_input` is byte-equal; there is no
   prefix or glob matching. On a match it returns `permissionDecision: "allow"` and consumes the
   grant, as one atomic check-and-consume. No match means no output, so the normal
   classifier runs.
5. **Expiry.** A grant expires 30m after approval. The card closes on expiry, and when the
   grant is consumed. Grants live in daemon memory, not on disk; a daemon restart drops them.
6. **Deny** closes the card and injects `[Leo Chat] Denied: <tool> <input>.` No grant is made.
7. **Failure is safe.** If the daemon is unreachable, or the lookup errors or times out (2s), the
   `PreToolUse` hook outputs nothing, so the call goes through normal permission handling.
   It never fails open.

## Scope
- Supervised claude agents only. A dispatch's denials keep going to its parent; nothing changes
  there.
- Config: `chat.approve_denied_actions` (bool, default `true`) under the existing `chat`
  config. False posts no cards and checks no grants.
- Fix the #378 wording: the `leo_chat_ask` description and `docs/configuration/chat.md` must
  stop saying that a chat answer satisfies the auto-mode classifier. They point to this flow
  instead.

## Security
- A `PreToolUse` allow also bypasses `hard_deny`. That is why matching is exact, one-shot,
  time-limited, and scoped to one agent.
- Only Evan's authenticated answer in Leo Chat creates a grant. The agent cannot create or
  widen one; the grant request API is reachable only from the daemon's own chat-answer path.
- The card shows the full input; nothing is truncated or summarized. What Evan approves is
  exactly what runs.

## Out of scope
- Approving a class of commands (globs, or persistent allow rules).
- Codex, opencode and other harnesses.
- Keystroke injection to fake typed input.

## Testing
- Unit (daemon): on denial, a card is posted once (dedupe); Approve creates a grant; the
  `PreToolUse` check allows an exact match exactly once; a near-miss (extra space, different
  args, other agent, other tool) is not allowed; expiry; Deny gives no grant; an unreachable or
  erroring daemon means the hook prints nothing; the config off switch.
- Live check on an isolated test daemon with a claude agent in auto mode. Force a denial with
  `--settings` `autoMode.soft_deny`, as in the spike. Approve from chat and confirm the retried
  call runs. Then confirm a second identical call is denied again.

## Addendum (2026-12-20): approvals from the Mac app over the socket
The Mac app (leoterm) answers chat cards over the unix socket, both locally and through an
SSH `-L` forward to a remote daemon's socket. It sends no credentials, so under the 403 rule it
can't approve denied cards. iOS answers over HTTPS with its paired device token, and that
works. Decision (Evan): the Mac app pairs like iOS, keeps its device token in the Keychain, and
sends it on the socket.

- The socket chat answer route accepts `Authorization: Bearer <token>`. A token that passes the
  same check the TCP routes use (a paired device token, or the operator API token) answers with
  `OriginOperator`.
- A Bearer header with an invalid token gets 401 and is never downgraded to a socket answer.
  With no header, behaviour is unchanged (`OriginSocket`).
- Trusting the socket peer's UID or process ancestry was rejected: agents run as the same user,
  and an agent can start a process outside its own process tree.
- The daemon's pairing flow must be usable by a Mac client that reaches the daemon only through
  the socket (locally or SSH-forwarded). If it isn't, the minimal change that makes it usable is
  in scope.
- #380 is not merged until the Mac side ships.
- Threat model (Evan, 2026-12-20): this protects against an agent approving its own denial by
  accident or casually. It does not protect against a deliberately malicious same-user agent,
  which can read the operator token from `~/.leo`, or run `leo pair` and redeem the code. This
  is accepted and documented in `chat.md`. The Mac app may run `leo pair --json` itself, locally
  and over its SSH connection.
