# Mid-turn steering for interactive dispatches

Status: draft · 2026-12-08

## Problem

`leo_send_dispatch` refuses a dispatch whose turn is running (`Send` gates on
`StatusIdle`, `interactive.go:808`; `InjectInto` refuses a busy composer). An
orchestrator that spots a wrong turn mid-run can only wait it out or cancel and
lose the work. Claude Code itself accepts input mid-turn: a prompt submitted
while a turn runs is queued and shown to the model at the next tool boundary.

## Decisions (Evan, 2026-12-08)

- **True steer**: the message reaches the subagent during its current turn. It
  does not start a separate follow-up turn and does not interrupt.
- **Same tool, automatic**: `leo_send_dispatch` on a running dispatch steers
  instead of refusing. No new parameter. Sends to an idle dispatch are unchanged.

## Scope

- v1 harness: **claude** interactive dispatches, bridged and unbridged (tmux).
- Out: headless (one-shot process, no input channel), codex, pi, opencode, agy.
  Sending to a running dispatch on those keeps today's refusal, with an error
  that names the reason ("steering is not supported for <harness>").
- Out: interrupt-and-redirect.

## Behavior

1. `leo_send_dispatch {id, message}` on a dispatch with status `running`
   delivers the message as a steer. All other statuses keep today's handling:
   `idle` is a normal follow-up, `needs_input` stays refused (answer with
   `decision`), and `waiting`/queued/releasing keep their current errors.
2. **Delivery**: the text is submitted into the running claude session so that
   claude queues it mid-turn. This happens even when the bridge is live,
   because the bridge's `prompt.submit` waits for idle. The mechanism is fixed
   by the verification spike below.
3. **Acknowledgement**: a steer counts as *delivered* when claude's
   UserPromptSubmit for that text is observed. If it is not observed within the
   existing ack window, the send resolves `lost · undelivered`. That is safe to
   retry. Never re-send on the strength of delivered alone.
4. **Attribution**: a steer opens no turn of its own. The call returns the id of
   the turn it steered (`steered into turn #N`). Waiting on that id yields that
   turn's result, as today. If claude finishes the turn before reaching a tool
   boundary and runs the queued prompt as its next turn, the steer's id resolves
   with the result of the Stop that drained it.
5. **One unseen steer per run**: a second steer before the first is delivered is
   rejected as transient ("a steer is already pending; wait and retry"). The
   existing one-queued-follow-up rule is unaffected.
6. **No double slot**: a steer uses the slot the running turn already holds. It
   never queues for a concurrency slot.
7. **No collateral loss**: a steer must not close or mark lost any earlier open
   orchestrator turn. Today's `openTurnLocked` → `loseUndeliveredLocked` must
   not run for a steer.
8. A steer is a leo send, not human typing: it does not set `record.Steered`.
   The existing human "steered" semantics are unchanged.
9. Run ends (Stop, cancel, release, daemon shutdown) while a steer is
   undelivered: the steer resolves `interrupted` or `lost` with the reason, the
   same as a queued follow-up today.

## Verification spike (first plan step, before any code)

Against a live claude dispatch, bridged and unbridged, establish:
- which input path gets a mid-turn prompt into claude's queue while the bridge
  is live (tmux paste into the composer under a spinner, the bridge, or the
  inbox socket);
- which hooks fire and when: UserPromptSubmit at submit or at drain, and with
  which session/turn ids; whether a queued prompt drained at a tool boundary
  produces its own Stop;
- how the composer classifier must change so that a busy-but-empty composer
  accepts a steer paste, while a composer holding text is still refused.

If the spike shows a requirement above can't be met, stop and bring it back
before planning further.

## Docs and tool text

Update the `leo_send_dispatch` description (`mcp/tools.go:632`; drop "Never send
while a turn is running") and `docs/configuration/dispatches.md` (send
semantics, statuses, known limitations).

## Testing

- Unit: send-gate matrix by status × harness; one-unseen-steer rule; no
  `loseUndelivered` on steer; attribution for both the folded-into-turn and the
  drained-as-next-turn cases; run-end resolution of an undelivered steer.
- Composer classifier: busy-empty accepts a steer, busy-with-text refuses.
- e2e (`make e2e`, isolated per the e2e env rule): a steer into a running
  claude dispatch changes its output.
- Live check on the production daemon after release: steer a real dispatch and
  confirm it changes course mid-turn, bridged and unbridged.
