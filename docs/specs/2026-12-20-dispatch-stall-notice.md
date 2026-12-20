# Dispatch stall notice

## Problem
Dispatched subagents sometimes stall for hours. Leo already detects this: the roster, the
observe API and `leo_wait` entries show `stalled`. But stalled is computed only on read
(`internal/consult/bridge_state.go` `isStalled`/`turnStalled`), so nothing tells the parent
agent. The user ends up nudging the parent by hand. The existing waiting notice
(`notify_waiting.go`) covers only runs in `StatusWaiting`, not stalled running turns.

## Goal
When a dispatch becomes stalled, the parent receives one notice for that stall and
can act on it without the user stepping in.

## Behavior
- **Detection**: `Dispatcher.Sweep` gets a per-run `stallNoticeLocked` next to
  `waitingNoticeLocked`. It uses the existing `isStalled(record, now)`: the same 10m and
  2h thresholds, with no new tunables.
- **Once per stall episode**: a stall episode is identified by the stalled turn's last
  activity time (`HookActivity`, or `StartedAt` when it's zero). The notice key is
  `<id>#stalled@<unix of that activity>`. Hook activity that resumes and then stops again
  starts a new episode, and a new notice.
- **Delivery**: through the existing durable notification pipeline, as a run notice.
  `isRunNoticeKey` must recognise it, so it never collects or releases the run. It uses the
  same transports, retries and 1h failure cap as the waiting notice.
- **Content**: one line naming the dispatch id and name, the role, how long since the last
  activity, and the stalled turn. It also names what the parent can do:
  `leo_send_dispatch` to steer or ask for status (mid-turn steering for claude dispatches),
  `leo_cancel`, or keep waiting.
- **Suppression** (no notice is created, or a pending one is dropped, when):
  - the parent is blocked in `leo_wait` on that run. That's the same rule as the waiting
    notice: `leo_wait` already shows `stalled` in its result.
  - the run is waiting on user input (`rec.NeedsInput`, approval pending). The user is the
    blocker, not the subagent.
  - the run reached a terminal state or was released before delivery.
- **Waiting-notice overlap**: a run in `StatusWaiting` that also passes the 2h stall
  threshold gets the stall notice too. The two say different things: quiet for 30m versus
  presumed stuck.

## Out of scope
- Auto-nudging the subagent, and escalating to Leo Chat (both considered and rejected).
- Changing the stall thresholds or how stalled is computed.
- Making `leo_wait` return early on a stall.

## Testing
Unit tests through `Dispatcher.Sweep` with an injected clock:
- a stalled turn produces exactly one notice, and further sweeps add none
- resumed activity followed by a new stall gives a second notice
- no notice under the threshold, or with an open tool or `Pending` work under 2h
- no notice while `NeedsInput` is set, or while the parent is in `leo_wait`
- a terminal or released run drops its pending stall notice
- the stall key passes `isRunNoticeKey`, and delivering it doesn't collect the run

Live check (isolated test daemon, never production): start a claude dispatch, `kill -STOP` its
harness process mid-turn, and confirm the parent receives exactly one stall notice about 10
minutes later; `kill -CONT` and verify no duplicate.
