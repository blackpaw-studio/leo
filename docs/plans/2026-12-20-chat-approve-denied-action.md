# Plan: approve an auto-mode-denied action from Leo Chat

Spec: `docs/specs/2026-12-20-chat-approve-denied-action.md` (source of truth). All Go tests `-race`.

## Code facts (verified by planner)
- Claude agents report hooks via `leo dispatch report` (`internal/cli/dispatch.go:321`), POSTing `{token: LEO_ATTENTION_TOKEN, payload}` to `POST /api/agent/hook` (TCP, bearer `LEO_API_TOKEN`); daemon maps token→agent via `attention.AgentForToken` + `adoptHookSession` (`internal/web/handlers_attention.go:147`, `handlers_chat.go:644`). `PermissionDenied` already reaches `chat.OnHook` (`prompts.go:283`), currently ignored.
- Derived hook subcommands follow `internal/harness/claude/settings.go:89`. Existing PreToolUse group is async + Bash-only.
- Permission cards: `KindPermission`, `Permission{Tool, Summary(≤300 runes), input}` in JSON `meta` (`store.go:85`) — no migration. `Recover` expires open permission cards on restart.
- Unix-socket chat answer route is unauthenticated (`handlers_chat.go:199`); TCP requires operator token/SSO (`web.go:811`).

## Decisions (orchestrator-approved)
- **Hook:** new `leo dispatch preapprove`, its own sync PreToolUse group, no matcher, `"timeout": 3`. **Installed only when `chat.approve_denied_actions` is on** (toggle needs agent relaunch — documented). Silent when `LEO_DISPATCH_ID` set or token/port missing.
- **Request:** `POST /api/agent/preapprove` `{token, payload}`; 2s client deadline covering stdin read + one HTTP attempt.
- **Output:** prints `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","permissionDecisionReason":"Approved in Leo Chat"}}` only on HTTP 200 with `data.allow==true`; otherwise nothing, exit 0.
- **Canonical key:** `chat.CanonicalToolInput(tool, raw)` in `internal/chat/denied.go`, computed once for card + match: decode `UseNumber`, re-encode sorted keys, `SetEscapeHTML(false)`. Bash drops only `description`; all other fields (`dangerouslyDisableSandbox`, `run_in_background`, `timeout`) are part of the key and shown on the card. (Tighter than spec's "full command" — approved: prevents replay with sandbox off.)
- **Grant store:** `deniedActions{mu; pending[key]msgID; grants[key]{msgID,expires}}`, key = `agent\x00tool\x00canonical`; in-memory; clock from `opts.Now/After`; `Consume` = lookup+expiry+delete under one lock.
- **Card:** `KindPermission` + `Permission.Denied`, `Reason`, full canonical input in meta and `Text` (not clipped). Buttons Approve/Deny → `allow`/`deny`. Unanswered card expires 30m after posting.
- **Grant creation internal only:** no route creates grants. `Service.Answer` gains `AnswerOrigin`; denied-action cards refuse `OriginSocket` with `ErrForbidden` (403). Only operator-authenticated TCP routes pass `OriginOperator`.
- **Config:** `chat.approve_denied_actions *bool`, nil=true, via `cfg.ChatApproveDeniedActions()`; documented in `config-reference.md` (chat has no schema-form entries).
- Subagent denials (`agent_id` set) still get a card; grant is per agent session — acceptable.

## Steps (TDD)
1. `TestCanonicalToolInput` (internal/chat/denied_test.go): key order/whitespace/number format equal; extra space in command, different args, different tool differ; Bash drops only `description`. → `go test -race -run TestCanonicalToolInput ./internal/chat/`
2. `TestOfferDeniedAction_PostsOnceWhileOpen`: 2 identical denials → 1 card with tool, full input, reason; other agent/input → 2nd card. `Service.OfferDeniedAction`; `HookEvent` gains `Reason`, `AgentID`; `OnHook` PermissionDenied case. → `-run TestOfferDeniedAction ./internal/chat/`
3. `TestAnswerDeniedAction_ApproveGrantsAndInjects` (1 grant + 1 inbound turn `[Leo Chat]`-framed `Approved: <tool> <input>. Run it again now, exactly as written.`), `TestAnswerDeniedAction_DenyNoGrant` (`Denied: <tool> <input>.`), `TestAnswerDeniedAction_SocketOriginForbidden`. Update `Answer` + 2 callers; reuse `insert`+`queues.enqueue` from `deliverAnswer`. → `-run TestAnswerDeniedAction ./internal/chat/`
4. `TestConsumeGrant_ExactlyOnce` (card closed `used`), `TestConsumeGrant_NearMissRefused` (table), `TestConsumeGrant_Expired` (30m+1ns, closed `expired`), `TestConsumeGrant_RaceOneWinner`. Add `Store.CloseAnswered(id, reason)`, `ClosedUsed`. → `-run TestConsumeGrant ./internal/chat/`
5. `TestRecover_ExpiresOpenDeniedCards`. → `-run TestRecover ./internal/chat/`
6. `TestChatApproveDeniedActionsDefault` + YAML round-trip. → `-run TestChatApproveDeniedActions ./internal/config/`
7. `handleAPIAgentPreapprove` in `internal/web/handlers_chat.go`, registered beside `/api/agent/permission`. Tests `TestAgentPreapprove_AllowsGrantedOnce`, `_UnknownTokenOrForeignSession` (allow:false), `_ConfigOff`, `TestAgentHook_DeniedNoCardWhenOff`. → `-run 'TestAgentPreapprove|TestAgentHook_Denied' ./internal/web/`
8. `newDispatchPreapproveCmd` in `internal/cli/dispatch_preapprove.go`. Tests with httptest: `TestPreapprove_PrintsAllowOnGrant`, `TestPreapprove_SilentOnDeny_500_BadJSON_Unreachable_Timeout` (injected deadline, no real wait), `TestPreapprove_SilentInDispatch`. → `env -u TMUX go test -race -run TestPreapprove ./internal/cli/`
9. `TestAttentionHooks_PreapproveGroup`: sync PreToolUse group, no matcher, `… dispatch preapprove`, timeout 3, present only when flag on; async Bash group unchanged. → `-run TestAttentionHooks ./internal/harness/claude/`
10. Wording fix (#378): `leo_chat_ask` description (`internal/mcp/chat.go`), `duplicateNote` (`internal/chat/framing.go`) + test, `Answer` comment; rewrite `docs/configuration/chat.md:186-202`, add "Denied actions" section; `config-reference.md`; `CHANGELOG.md`.

## Final verification
- `make test`, `make lint`
- `env -i HOME=$HOME PATH=$PATH TMUX_TMPDIR=$(mktemp -d) make e2e` (hook settings + new subcommand).
- Live check on isolated test daemon (own LEO_HOME/port/TMUX_TMPDIR; never `leo service restart`): force denial with `--settings '{"autoMode":{"soft_deny":[…]}}'`, approve over TCP with operator token, retry runs, identical second call denied again with a new card. Also note the per-tool-call latency the sync hook adds.

## Accepted risks / follow-ups
- Same-user agent could read the operator token from leo.yaml (deliberate credential exfiltration required).
- Socket-only clients can't approve denied cards (fails closed, 403). Confirm Leo.app/leoterm answer over TCP.
- Clients (leoterm, iOS) need a contract hand-off to render `permission.denied`, `reason`, full input; `Text` carries the full input as fallback.
