# Plan: mid-turn dispatch steering

Spec: `docs/specs/2026-12-08-dispatch-steering.md` (source of truth). Spike: `docs/specs/2026-12-08-dispatch-steering-spike.md`.
Branch `feat/dispatch-steer`. TDD for every logic step; each step commits on its own.

## Contract fixed up front (so steps 3, 4, 5 can run in parallel)

- Bridge command (daemon → mod): `{"id","op":"steer","text"}`. The mod acks `ok:true` once it has *called*
  `$.prompt.submit({text, wait:false})`, without awaiting it. It acks `ok:false` with an `unsupported:` prefix when
  `wait:false` is refused.
- `turn.complete` report gains an optional `folded: [command_id…]` key: the steers that folded into that turn.
- New event `steer.drop` `{command_id, message}`: a steer's submit resolved `{drop}` or rejected after its ack.
- Turn record: `Turn.Steer bool` (`json:"steer,omitempty"`), `Turn.SteeredInto string` (`json:"steered_into,omitempty"`),
  `runState.pendingSteer string` (turn id of the unseen steer), `SendResult.SteeredInto string` (`json:"steered_into,omitempty"`).
- Refusals: `dispatch is running; steering is not supported for <harness>` (and `… for headless dispatches`);
  `a steer is already pending; wait and retry`; `steering is not supported by this claude version`.

## Steps

### 0. Capture real hook and transcript fixtures (independent; blocks the tests in 7 and 11)
- Throwaway claude 2.1.340 on a private tmux server (`tmux -L steerplan`) with a temp `--settings` hook logger, as
  the spike did. No leo daemon, never the production socket.
- Record UPS/Stop payloads (`prompt_id`, `session_id`, `transcript_path`) for: folded steer, drained steer, steer over
  an already-queued human message, and Escape with a queued paste (the unbridged abort case, untested so far).
- Answer: does the steer's UPS carry N's `prompt_id` or its own? Which `prompt_id` does drained Stop #2 carry?
- Save sanitized fixtures to `internal/consult/testdata/steer/*.jsonl` (hook payloads plus transcript excerpts; this repo
  is public, so scrub paths and ids). Note the answers in the commit message.

### 1. Composer classifier: busy-empty (independent)
- `internal/tmux/composer.go`: add `ComposerBusyEmpty` and its `String()` "busy-empty". Add `isClaudeQueuedHint(content string) bool`.
  `ClaudeComposerClassifier` computes `busy := isClaudeStatusBusy(lines[:top])` and emptiness independently
  (empty, placeholder or queued hint, and no non-blank rows below the composer line), then returns BusyEmpty / Busy / Empty / Draft.
  Never key off the footer's `esc to interrupt`. Other harness classifiers are unchanged.
- Failing tests (`composer_test.go`, using the spike's three captures as fixtures):
  `TestClaudeComposerBusyEmpty` (spinner plus `❯ ` → BusyEmpty), `TestClaudeComposerBusyQueuedHint` (spinner plus
  `Press up to edit queued messages` → BusyEmpty), `TestClaudeComposerBusyDraft` (spinner plus draft, no esc footer → Busy),
  `TestCodexComposerBusyUnchanged`.
- Verify: `go test -race -run 'TestClaudeComposer|TestCodexComposer' ./internal/tmux/`

### 2. InjectInto allow-busy-empty option (after 1)
- `internal/tmux/inject_into.go`: `type InjectOption func(*injectOptions)`, `func AllowBusyEmpty() InjectOption`,
  `InjectIntoWith(ctx, tmuxPath, paneID string, classify ComposerClassifier, text string, beforeEnter func() error, command CommandFunc, opts ...InjectOption) error`.
  BusyEmpty is pasteable only with the option. Busy (draft) stays `ErrComposerBusy` either way. The paste-confirm loop is
  unchanged, so check `composerPasteConfirmed` against a queued-hint baseline.
- Failing tests: `TestInjectIntoBusyEmptyRefusedByDefault`, `TestInjectIntoBusyEmptyAllowed` (asserts argv: paste-buffer then Enter),
  `TestInjectIntoBusyDraftRefusedWithOption`, `TestInjectIntoBusyEmptyQueuedHintConfirms`.
- Verify: `go test -race -run TestInjectInto ./internal/tmux/`

### 3. Bridge protocol, Go side (independent)
- `internal/bridge/protocol.go`: `OpSteer`, `func Steer(text string) Command`, `Validate` (text required), wire shape
  `wireSteer{ID, Op, Text}`. `Report.Folded []string` on turn.complete, added to `reportKeys`. `EventSteerDrop = "steer.drop"`
  (command_id, message). `HookPayload` maps `folded` → payload key `folded_command_ids` and `steer.drop` → event `steerdrop`.
- Failing tests (`protocol_test.go`): `TestSteerCommandWire`, `TestSteerRequiresText`, `TestParseReportTurnCompleteFolded`,
  `TestParseReportSteerDrop`, `TestHookPayloadSteerDrop`.
- Verify: `go test -race -run 'Steer|Folded' ./internal/bridge/`

### 4. Mod: steer command (parallel with 3 under the contract above)
- `bridgemod/leo-bridge/hooks/protocol.js`: add `steer` to `OPS`. `parseCommand` returns `{id, op:'steer', text}`.
- `hooks/register.js`:
  - `runSteer($, command)` runs off `commandChain` like `interrupt`. `steer` joins `HANDED_OFF_OPS`, so a reload never resubmits.
  - It calls `$.prompt.submit({ text, wait: false })` and acks at call time. If the call rejects within one tick, it acks
    `ok:false, error:'unsupported: …'`.
  - It tracks `{stamp:{commandId, origin:'plugin'}, queuedOver: <running turnId>, steer:true}` in `pendingSubmits`.
  - On `turn.step(N)`, it records the steer ids queued over N before `foldQueuedInto`. `turnCompleteReport` sends them
    as `folded`.
  - A drained steer is released by `releaseQueuedAfter` and taken by `takeTurnOwner`, so the next `turn.start` carries
    its `command_id`.
  - A later `{drop}` or rejection runs `forgetSubmit` and sends a `steer.drop` event.
- Failing tests (`tests/bridge.test.ts`): `steer: submits wait:false and acks before the promise settles`,
  `steer: folded at turn.step is listed in turn.complete folded`, `steer: drained turn.start carries its command_id`,
  `steer: drop after ack sends steer.drop`, `steer: rejected wait:false acks unsupported`, `steer: does not wait behind a queued deliver`.
- Verify: `claude plugin test internal/harness/claude/bridgemod/leo-bridge` and `go test -race ./internal/harness/claude/bridgemod/`

### 5. Send gate and steer turn record (independent; uses a fake runtime)
- `internal/consult/interactive.go` `sendInteractive`. Existing checks stay in order (released, parked, mode, awaitingSlot,
  queuedSend, needs_input, waiting). The `releasing` check moves above the status gate. Then:
  - idle → unchanged.
  - running: harness ≠ claude → `steering is not supported for <harness>`.
  - running with only start-pending turns (`startPendingLocked`) → today's `dispatch is running`.
  - running with `pendingSteer` set → transient `a steer is already pending; wait and retry`.
  - otherwise, steer.
- Headless: `continueHeadless` (`continuation.go`) turns a non-terminal status into `dispatch is running; steering is
  not supported for headless dispatches`.
- `func (d *Dispatcher) openSteerLocked(s *runState, text string) *Turn`: a `buildTurnLocked`-style append. No
  `loseUndeliveredLocked`, `SlotHeld:false`, `Steer:true`, `SteeredInto` = `lastWorkingTurnLocked(s).TurnID`. It sets
  `pendingSteer` and never touches the slot queue.
- Steer turns are exempt in `interactiveStatusLocked` (an undelivered steer never makes the run `queued`),
  `startPendingLocked`, `closeWorkingLocked`'s no-working fallback and `adoptStopLocked`'s oldest-unbound pick (an
  undelivered steer is no Stop's owner). `closeTurnLocked` clears `pendingSteer`.
- Failing tests (new `internal/consult/interactive_steer_test.go`):
  - `TestSendGateMatrix`, table over status × harness × mode: idle → follow-up; running claude interactive → steer;
    running codex/pi/opencode/agy → harness refusal; headless running → headless refusal; needs_input, waiting, queued
    and releasing → unchanged errors.
  - `TestSteerOneUnseenPerRun`.
  - `TestSteerDoesNotLoseUndeliveredTurns` (an earlier open orchestrator turn stays open).
  - `TestSteerTakesNoSlot` (slots full: the steer is not queued and `AcquireOrEnqueue` is never called).
  - `TestSteerResultNamesSteeredTurn` (`SteeredInto` = N, own `#K` id).
  - `TestUndeliveredSteerKeepsStatusRunning`.
  - `TestQueuedFollowUpRuleUnaffected`.
- Verify: `go test -race -run 'TestSendGate|TestSteer|TestQueuedFollowUp' ./internal/consult/`

### 6. Steer delivery through the runtime (after 2, 3, 5)
- `internal/consult/interactive.go`: optional `type steeringRuntime interface { Steer(ctx context.Context, paneID, text string, arm func() error) error }`.
  A runtime without it → refusal as unsupported.
- `func (d *Dispatcher) deliverSteer(ctx context.Context, s *runState, turnID, message string) (SendResult, error)` mirrors
  `deliverSend`. Its gate `steerable(s, turnID, pane)` requires a working turn, not a start-pending one. It sets a command
  id; `arm` arms the steer.
- `interactive_runtime.go`: `(*TmuxInteractiveRuntime).Steer`. Bridge live → `steerOverBridge`; otherwise `inject` with
  `tmux.AllowBusyEmpty()`. A draft maps to transient `composer holds a draft; wait and retry`.
- `interactive_bridge.go`: `func steerOverBridge(ctx context.Context, hub *bridge.Hub, d bridgedDispatch, timeout time.Duration, text string, arm func() error) error`.
  An ack ok marks the steer delivered (no key bind). An `unsupported:` ack → `ErrSteerUnsupported`. Unlike a deliver,
  an ack timeout is not "accepted": the steer closes `lost · undelivered`.
- Failing tests: `TestSteerBridgedAckMarksDelivered`, `TestSteerBridgedAckTimeoutLostUndelivered`,
  `TestSteerBridgedUnsupportedRejected`, `TestSteerUnbridgedPastesIntoBusyEmpty`, `TestSteerUnbridgedDraftTransient`,
  `TestFollowUpStillRefusesBusyEmpty`.
- Verify: `go test -race -run 'TestSteer|TestFollowUpStill' ./internal/consult/`

### 7. Unbridged acks and attribution (after 0, 5; same files as 8, so give 7 and 8 to one implementer or run them serially)
- Ack = UPS for the steer text (`interactive.go` Report `userpromptsubmit`; `interactive_ids.go`):
  - Unkeyed: the armed steer → `deliverTurnLocked`, and `OpenTools` is not cleared for a steer.
  - Keyed under N's key: `noteKnownSubmitLocked` delivers the pending steer whose normalized text matches, without
    setting `Steered`.
  - Keyed under a new key: `claimSentTurnLocked`'s armed branch delivers it and binds it.
- Arm expiry with the steer undelivered (`Sweep`/`expireArmedLocked`) → `TurnLost` "undelivered; safe to retry".
- Folded vs drained at Stop(N): new `internal/consult/steer_transcript.go`,
  `func steerFoldedInTranscript(read TranscriptReader, path, text string, since time.Time) (bool, error)`, looks for a
  `queued_command` attachment matching the text.
  - `stopKeyedLocked`/`stopUnkeyedLocked`: a folded steer closes with N's outcome and text; a drained one stays open.
  - Unreadable transcript → treat as folded and log it.
- The drained Stop with no UPS goes to the open drained steer:
  - unknown key → `adoptStopLocked` (single working unbound turn);
  - N's already-closed key → new `adoptDrainedSteerLocked(s *runState, key string) *Turn`, consulted before the
    "closed harness turn" ignore.
- Steered suppression: no `record.Steered` for a submit or turn that matches the pending steer (Report unkeyed branch,
  `noteKnownSubmitLocked`, `openUserTurnLocked`).
- Failing tests (fixtures from step 0): `TestSteerUnbridgedFoldedResolvesWithStopN`,
  `TestSteerUnbridgedDrainedResolvesWithSecondStop`, `TestSteerUnbridgedDrainedStopUnderClosedKey`,
  `TestSteerUnbridgedNotSteered`, `TestSteerOverQueuedHumanMessage`, `TestSteerArmExpiryLostUndelivered`.
  Each also asserts that turn N resolves as usual.
- Verify: `go test -race -run TestSteerUnbridged ./internal/consult/`

### 8. Bridged attribution and drop (after 3, 5)
- Folded: `stopKeyedLocked` (bridge key) closes the open steers whose `commandID` ∈ `folded_command_ids` with N's result.
- Drained: `claimSentTurnLocked` (bridge branch) also claims a *delivered*, unbound steer by `command_id` on the next
  `turn.start`; that turn's complete resolves it.
- A tmux-fallback steer (no stamp) reaching `turn.start` as `origin: composer` is claimed by text, so `Steered` stays unset.
- Report `steerdrop` → close that steer `TurnInterrupted` with the drop reason. `turn.complete reason:aborted` for N
  closes N's unentered steers `TurnInterrupted` (a late drop event is then ignored).
- Failing tests: `TestSteerBridgedFoldedResolvesWithTurnN`, `TestSteerBridgedDrainedClaimedByCommandID`,
  `TestSteerBridgedDropInterrupted`, `TestSteerBridgedAbortedTurnInterruptsSteer`, `TestSteerBridgedTmuxFallbackNotSteered`.
- Verify: `go test -race -run TestSteerBridged ./internal/consult/`

### 9. Run-end resolution (after 5; independent of 6–8)
- `finishInteractiveLocked`/`endedTurnText`: an open steer resolves `interrupted` (cancel/timeout) or `lost`, with the
  text "dispatch ended before this steer was seen to run: it may not have run. It began: …".
- `release.go` `endWaitingTurnsForReleaseLocked`: released, with reason. Daemon shutdown: the same path as the queued
  follow-up (`shutdownQueuedText` analogue). All of these clear `pendingSteer`.
- Failing tests: `TestSteerUndeliveredOnStopResolves`, `TestSteerOnCancelInterrupted`, `TestSteerOnReleaseReleased`,
  `TestSteerOnShutdownLost`.
- Verify: `go test -race -run 'TestSteerOn|TestSteerUndelivered' ./internal/consult/`

### 10. Docs and tool text (independent; final wording after 5)
- `internal/mcp/tools.go:632`: drop "Never send while a turn is running." Add: a send to a running claude interactive
  dispatch steers the current turn (it is seen at the next tool boundary, or runs next if the turn ends first). It
  returns its own turn id and names the steered turn. One unseen steer at a time. Other harnesses and headless refuse
  while running. Never re-send on delivered alone.
- `tools.go:678` result rendering: append `steered into turn #N` when `SteeredInto` is set. Mirror the field wherever
  `SendResult` crosses the daemon socket.
- `docs/configuration/dispatches.md`: send semantics, the statuses table, steer resolution (folded/drained/dropped), and
  known limitations (claude only, a draft blocks an unbridged steer, the version gate).
- Failing test: `TestSendDispatchRendersSteeredInto` in `internal/mcp`.
- Verify: `go test -race -run TestSendDispatch ./internal/mcp/`

### 11. e2e (after 1, 2, 5, 6, 7)
- `e2e/fakeclaude/main.go`: a `FAKECLAUDE_TUI=claude` mode. It draws a `❯` box, and during `FAKECLAUDE_REPLY_DELAY_MS`
  shows a spinner above the box and the queued hint after a mid-turn submit. It reads stdin concurrently and fires UPS at
  submit with the `prompt_id` shape found in step 0. It writes the transcript enqueue entry and the `queued_command`
  attachment, and folds the steer into a single Stop ("FAKE-REPLY: … STEER: <text>").
- `e2e/interactive_dispatch_test.go` `TestInteractiveDispatchSteerChangesOutput`: send while running, then wait on the
  steer id. Its result and turn N's both contain the steer text, `steered_into` = N, and `record.steered` is false.
- e2e sits behind `//go:build e2e`, so `go test ./...` skips it. Run it from a plain shell, never from a dispatch pane:
  `env -i HOME=$HOME PATH=$PATH TMUX_TMPDIR=$(mktemp -d) E2E_RUN=Steer make e2e`

### 12. Integration gate (after all)
- Check load first. Run `make test`, `make lint`, `claude plugin test internal/harness/claude/bridgemod/leo-bridge`, and
  the full `env -i HOME=$HOME PATH=$PATH TMUX_TMPDIR=$(mktemp -d) make e2e` (under `heavy`, in the background).

### 13. Live check on an isolated test daemon (after 12, before release)
- Separate `LEO_HOME`, own port, launched by hand. Never `leo service restart`: it hits production launchd. Stop it by
  killing the test PID.
- Bridged claude dispatch:
  - 3× `sleep 15` prompt, steer "also say BANANA": one Stop, both ids carry BANANA, `steered into turn #1`.
  - No-tool essay, steer "end with KUMQUAT": drained, so the steer id resolves with the second turn.
  - Steer over a typed draft: the draft survives.
  - `leo_interrupt` with the steer unseen: interrupted.
  - Second steer while one is pending: refused.
- Unbridged (template with the bridge disabled): the same fold and drain cases, a draft refused, an idle follow-up
  unchanged, and the Escape-with-queued-paste outcome recorded.
- Record pane captures in the PR. Afterwards, kill the test daemon and its `leo-*` sessions, and delete the temp
  `LEO_HOME`.

## Parallelism
- Wave 1, all at once: 0, 1→2 (one implementer), 3, 4, 5, 10 (draft).
- Wave 2: 6 (needs 2, 3, 5); 7+8 together (needs 0, 3, 5; shared files); 9 (needs 5).
- Wave 3: 11, then 12, then 13.

## Risks / open questions
1. **A silent `wait:false`.** A claude that ignores `wait:false` instead of rejecting it turns a steer into a wait-for-idle
   follow-up. The ack would still look fine. The minimum version is unknown. Check whether the mod API exposes the
   Claude Code version; if so, refuse below 2.1.340.
2. **Late execution after an ack timeout.** A bridged steer can still be executed after its ack timed out and resolved
   lost, which duplicates on retry. Check whether `Hub` can withdraw an unsent command on timeout; if not, record it as
   an accepted risk.
3. **Unknown `prompt_id` behavior.** The steer's UPS and drained Stop #2 `prompt_id` are unknown until step 0. Step 7's
   key routing covers all three cases, but the fixtures decide which ones are real.
4. **Transcript flush timing.** If the `queued_command` attachment isn't flushed before the Stop hook fires, a folded
   steer reads as drained and stays open until run end. The fallback only covers an unreadable transcript. Watch for it
   in step 13.
5. **Duplicate notifications.** The steer id and turn N resolve with the same Stop, so notify may send two
   notifications for one result. Confirm with the orchestrator whether that is acceptable or should be coalesced. The
   spec says notify works unchanged.
6. **Mod test harness.** `claude-code/testing` may not model `wait:false` or `{drop}`. If it doesn't, the mod tests need a
   harness stub, and step 13 carries the real proof.
7. **Running with no working turn.** A dispatch that reads running with only a start-pending follow-up keeps today's
   `dispatch is running` error, not a steer. This is a deliberate reading of spec Behavior 1; flag it to Evan if that
   is wrong.
8. **Fold detection on turn.step.** Folding is detected at the first `turn.step` after the call. A step that starts
   between the call and the tool boundary would mis-fold. The spike saw none; step 13 checks the 3× sleep case.

## Orchestrator decisions on the risks (2026-12-08)

- **R1:** if the mod API exposes the Claude Code version, refuse a steer below 2.1.340 as unsupported. If it doesn't,
  rely on the rejection check and note the gap in the PR.
- **R2:** if `Hub` can withdraw an unsent command on ack timeout, do it. Otherwise this is an accepted risk (PR body).
- **R5:** coalesce. When a steer *folds* into turn N and the same caller is notified for N, send one notification:
  N's, with a line naming the steer id it covered. The steer id still resolves for `leo_wait`. A drained steer
  notifies on its own.
- **R7:** accepted as written. With only a start-pending turn there is nothing running to steer, so keep today's error.
- **Execution:** wave A = steps 1–4 (tmux plus the bridge transport, Go and mod). Wave B = steps 0, 5, 9 (consult
  turn record). Each runs in its own worktree; their file sets don't overlap. Then wave C = steps 6–8, 10, 11 on the
  merged branch. 12–13 run at the gate.
