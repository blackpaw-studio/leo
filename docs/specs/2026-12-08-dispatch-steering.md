# Mid-turn steering for interactive dispatches

Status: approved · 2026-12-08 · revised after spike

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
2. **Delivery** (mechanism fixed by the spike, `2026-12-08-dispatch-steering-spike.md`):
   - *Bridged*: a new bridge `steer` command. The mod calls
     `$.prompt.submit({ text, wait: false })`, which lets the prompt enter the
     running turn after the tool calls under way. No composer and no paste, it
     works over a human draft, and its origin is `plugin`. A claude version
     that rejects `wait: false` is refused as unsupported.
   - *Unbridged*: tmux paste + Enter. The composer classifier gains a
     busy-empty state (spinner live, composer empty or showing claude's
     queued-messages hint) that a steer may paste into. Busy with a draft is
     still refused, and so are ordinary follow-ups in either busy state.
3. **Acknowledgement**: a steer counts as *delivered* when (bridged) the mod
   acks that it called `$.prompt.submit`, without waiting on its promise, or
   (unbridged) claude's UserPromptSubmit for that text is observed. Both
   happen promptly. Entry into the turn can come minutes later, at the end of
   the current tool call, and must not be the ack. Missing the ack window
   resolves `lost · undelivered`, which is safe to retry. Never re-send on the
   strength of delivered alone.
4. **Attribution**: a steer opens no harness turn. The call returns its own
   turn id (`<run>#K`, so `leo_wait` and notify work unchanged) and names the
   turn it steered (`steered into turn #N`). The steer's id resolves with the
   result of the Stop that covered it, and turn N still resolves as usual. *Folded* (seen at a tool boundary): it resolves with
   turn N's Stop. *Drained* (turn N ended before a tool boundary, so claude runs
   the steer as its next turn): it resolves with that next turn's Stop.
   Bridged: the mod tracks the steer like a deliver and routes the next
   `turn.start`. Unbridged: Stop(N)'s transcript has no `queued_command` for the
   text, and a second Stop follows with no UserPromptSubmit before it. Leo's
   turn tracking must accept that Stop.
5. **One unseen steer per run**: a second steer before the first is delivered is
   rejected as transient ("a steer is already pending; wait and retry"). The
   existing one-queued-follow-up rule is unaffected.
6. **No double slot**: a steer uses the slot the running turn already holds. It
   never queues for a concurrency slot.
7. **No collateral loss**: a steer must not close or mark lost any earlier open
   orchestrator turn. Today's `openTurnLocked` → `loseUndeliveredLocked` must
   not run for a steer.
8. A steer is a leo send, not human typing: it does not set `record.Steered`.
   A tmux-pasted steer reaches the bridge as `origin: composer`, so a
   pending-steer marker must suppress the human-steered path for it. The
   existing human "steered" semantics are unchanged.
9. Run ends (Stop, cancel, release, daemon shutdown) while a steer is
   undelivered: the steer resolves `interrupted` or `lost` with the reason, the
   same as a queued follow-up today. Bridged, an
   aborted turn resolves the submit as `{drop: ...}`, which maps to
   `interrupted`.

## Verification spike

Done: `2026-12-08-dispatch-steering-spike.md` (Claude Code 2.1.340). Not yet
verified: the daemon end of the bridge `steer` command, the unbridged abort
case, and a steer on top of an already-queued human message. The plan covers
these.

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
