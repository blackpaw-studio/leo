# Dispatch stall notice — implementation plan

Spec: `docs/specs/2026-12-20-dispatch-stall-notice.md` (source of truth). Template: `internal/consult/notify_waiting.go` + `notify_waiting_test.go`.

## Findings
- **Episode on multi-turn runs**: `HookActivity` is run-level (read by `turnStalled`, bridge_state.go:90). Episode = `rec.HookActivity` if set, else `StartedAt` of the first open turn `turnStalled` flags — matches `isStalled`, so key and roster agree.
- **NeedsInput**: only `refreshNeedsInputLocked` (permission.go:163) sets/clears `Status=StatusNeedsInput` + `NeedsInput`. Suppress on `Status==StatusNeedsInput || NeedsInput!=nil`.
- **Drop on terminal/release**: waiting notice is suppressed at delivery by `runNoticeReady` (notify_close.go:108) via `waitingNoticeStale`. Stall needs `stallNoticeStale`: terminal, `s.releasing`, needs-input, `!isStalled`, or key ≠ current episode key.
- **Waiting + stall**: distinct infixes/keys; waiting at 30m, stall at 2h. Not confusing.

## Decisions (orchestrator)
- **Episode floor after approval**: record `s.needsInputClearedAt` when NeedsInput clears; episode time = `max(HookActivity-or-StartedAt, needsInputClearedAt)`, and the stall check measures from that floor for the notice. Prevents a notice right after a long-pending approval. (Spec intent: user-blocked time is not a subagent stall.)
- **Settling runs**: skip `StatusSettling` like `refreshNeedsInputLocked` does.

## Steps (TDD, `internal/consult/`)
1. **Key + classification** — `notify_stall.go`: `stallNoticeInfix="#stalled@"`, `stallNoticeKey`, `isStallNoticeKey`; add to `isRunNoticeKey` (notify_waiting.go:30).
   Test `TestStallNoticeKeyIsRunNotice`. Verify: `go test -race -run TestStallNoticeKey ./internal/consult/`
2. **Episode + detection** — `stallEpisodeLocked(s) (time.Time, bool)`, `(d) stallNoticeLocked(s, now)` mirroring `waitingNoticeLocked`; gates: not stalled (from episode floor), needs input, settling, `waitCoversRunLocked`, key exists → return. Same disposition rules (suppressed when `!Notify`/no caller pane/harness). Call after `d.waitingNoticeLocked(s, now)` (interactive.go:~1458).
   Tests (`notify_stall_test.go`, helper `startNotifyingRunning` modelled on `startNotifyingWaiting` in release_waiting_test.go:13, plus `sweepAt`):
   - `TestStallNoticeFiresOnceAfterThreshold` (none at 9m; one at 10m containing id, name, role, quiet 10m, turn, `leo_send_dispatch`, `leo_cancel`; none added at +1m/+4h; status unchanged)
   - `TestStallNoticeRearmsAfterActivity` (2 distinct keys)
   - `TestStallNoticeUsesLongThresholdForOpenToolOrPending` (none at 1h59m, one at 2h)
   - `TestStallNoticeSuppressedWhileNeedsInput`
   - `TestStallNoticeNotFiredRightAfterApprovalClears` (permission pending 30m, cleared → no notice until 10m after clear)
   - `TestStallNoticeSkipsSettling`
   - `TestStallNoticeHeldWhileAWaitCoversTheRun`
   - `TestStallNoticeAlongsideWaitingNotice`
   Verify: `go test -race -run 'TestStallNotice' ./internal/consult/`
3. **Message** — `stallNoticeMessage(rec, quiet, turnID)`: `[leo] dispatch <id> (<name>) · <role> stalled on turn <n> · quiet <d> · leo_send_dispatch to steer or ask for status, leo_cancel it, or keep waiting`; through `sanitizeNotification`.
4. **Delivery gating** — `runNoticeReady`: hold while a wait covers the run and not stale; suppress when stale. `deliveryMessage` (notify_inline.go:46): header only, like waiting.
   Tests: `TestStallNoticeDroppedWhenRunEnds`, `TestStallNoticeDroppedWhenActivityResumes`, `TestStallNoticeDeliveredHeaderOnlyAndDoesNotRelease`.

## Final verification
- `go test -race -run 'Notice|Stall|Waiting' ./internal/consult/`; `make test`; `make lint`
- e2e only if a notification wire format changes (not expected); if run: `env -i … TMUX_TMPDIR=$(mktemp -d) make e2e`
- Live check on isolated `LEO_HOME` daemon only (never `leo service restart`).

## Accepted risks
- Follow-up turn on a stale `HookActivity` inherits existing `isStalled` behaviour; UserPromptSubmit bumps activity, so rare.
- Restart: notice persists via `restorePendingNotifications`; episode key derives from persisted fields — `needsInputClearedAt` must be persisted too, or a restart within 10m of an approval could fire early (acceptable if not persisted; note in code).
