# Dispatch steering: verification spike findings

Status: spike complete · 2026-12-08 · Claude Code 2.1.340 · no product code written

Companion to `2026-12-08-dispatch-steering.md`. All evidence is live, from throwaway
claude sessions on a private tmux server (`tmux -L steerspike`), a temp `--settings`
file that logs every hook's stdin JSON with a ms timestamp, and a throwaway probe mod
(`--plugin-dir`) that logs `prompt.submit`/`turn.*` and can call `$.prompt.submit` on
a file trigger. The production daemon was never touched and no leo daemon was started.

**Caveat on "bridged".** The probe mod is not the leo bridge, and no test daemon was
used (host load was 350–400 throughout). I verified (a) the probe mod's hook and
`$.prompt.submit` behavior, (b) the real `leo-bridge` mod loaded with a dead
`LEO_BRIDGE_BIN` (no daemon): a tmux steer still queues and folds. What is *not*
verified is the daemon end of a new bridge `steer` command (ack plumbing).

## Summary

| Question | Answer |
|---|---|
| Does claude queue a mid-turn paste (unbridged)? | Yes. Seen by the model at the next tool boundary. |
| Does bridged claude still accept a tmux paste? | Yes, identically. |
| Does the bridge's `prompt.submit` wait for idle? | Yes (default). But **`$.prompt.submit({ wait: false })` enters the running turn**: a true steer with no tmux and no composer. |
| Inbox socket? | Works at a tool boundary, only with `crossSessionInbound: accept`; silently dropped otherwise. |
| Classifier change? | Split busy into busy-empty vs busy-with-draft (§3). |

## Q1. Unbridged claude, tmux paste mid-turn

Method: `paste-buffer -p` then `Enter` into the pane while a turn runs.

**Tool-boundary case** (prompt: three `sleep 15` Bash calls, steer pasted 5s in):

```
..412243 UserPromptSubmit  "Run `sleep 15` three times..."
..414638 PreToolUse        sleep 15
..427573 UserPromptSubmit  "STEER-A: after the sleeps, also say BANANA before DONE."   <- at Enter, mid-tool
..434358 PostToolUse
..436462 PreToolUse                                                                       <- model has it now
 ... 
..477100 Stop              last_assistant_message "BANANA DONE"                           <- only Stop
```

- Claude queues it. Composer shows `❯ Press up to edit queued messages` while the queue is non-empty.
- **UserPromptSubmit fires at submit time** (Enter), mid-turn, same `session_id`, with the steer text. Not at drain.
- Transcript: `queue-operation enqueue` at submit, `queue-operation remove` + an attachment
  `{"type":"queued_command","prompt":"STEER-A: ...","source_uuid":..,"delivery_id":..}` at the tool boundary,
  and the next API request carries `"The user sent a new message while you were working:\nSTEER-A: ..."`.
- **Folded into the running turn**: no `turn.start`, no second Stop. One Stop for the whole turn.

**Turn ends before any tool boundary** (essay prompt, no tools; steer pasted 3s in):

```
..491409 UserPromptSubmit  "Write a 350 word essay..."
..495779 UserPromptSubmit  "STEER-B: end the essay with the exact word KUMQUAT."   <- submit time
..501338 Stop              (essay)                                                  <- Stop #1
..507018 Stop              (essay + KUMQUAT)                                        <- Stop #2, drained turn
```

- Transcript: `queue-operation enqueue` ... `queue-operation dequeue` after the turn ended, then a plain
  `user` line with the steer text, then its own assistant turn.
- **The drained prompt gets its own turn and its own Stop, and NO second UserPromptSubmit** (the UPS already
  fired at submit). So Stop #2 arrives with no UPS before it.
- Hooks alone cannot tell folded from drained at the first Stop. Two reliable discriminators:
  the Stop payload's `transcript_path` (folded: a `queued_command` attachment with the text exists; drained:
  `queue-operation dequeue` + a user line follow), or "a second Stop arrives with no UPS".

## Q2. Bridged claude

**tmux paste still reaches the composer** with a mod loaded. Probe mod and the real `leo-bridge` mod both showed
the same queue/fold behavior as Q1 (`'DONE GRAPE'`, one Stop, UPS at submit).

**The mod sees every composer submit.** The mod's `prompt.submit` hook fires at submit with
`turnId` = the running turn, `origin: {kind: "composer"}`, and its result returns ~1.5s later (queued). The
folded prompt then shows as a `turn.step` index+1 of the same turn with no `turn.start`:

```
prompt.submit  text=STEER-C turnId=881a7d48 origin=composer
turn.step      turnId=881a7d48 index=1      <- folded, no turn.start
turn.complete  turnId=881a7d48 answer="BANANA\nDONE"
```

`register.js` already models this exactly (`queuedOver`, `foldQueuedInto` on turn.step, `releaseQueuedAfter`
on turn.complete, `takeTurnOwner` on turn.start). Attribution for a tmux steer is already solved on the bridged path.

**Default `$.prompt.submit` waits for idle** (what `runDeliver` does today): called mid-turn, it resolved
0.3s *after* `turn.complete`, then `turn.start` + its own Stop (`'DONE\nPLUM'`). Confirms the spec's premise.

**`$.prompt.submit({ text, wait: false })` is a true steer.** The 2.1.340 typings: *"`false` lets the prompt enter
the running turn of the main conversation, after the tool calls under way ... interrupts nothing, may wait to
start the next turn"*. Verified:

- Tool-boundary turn: called at t=35.1s, promise resolved at t=50.4s (the tool boundary), folded at `turn.step`
  idx 1, no `turn.start`, one `turn.complete` (`'CHERRY\nDONE'`), one Stop. UPS (command hook) fired at the
  boundary (enter time), not at call time.
- No-tool turn: `turn.complete(T1)` -> promise resolves +0.35s -> `turn.start(T2)` with text
  `"The steerprobe plugin sent a message:\nSTEER-E..."` (bare if `asUser: true`) -> Stop #2. Drained as the next turn.
- **Works with a composer draft present.** Draft `my half typed draft` was untouched after the steer entered
  (`'DONE\n\nHONEY'`). A tmux paste cannot do this (the classifier must refuse a draft).
- **The plugin's own submit raises no `prompt.submit` hook** (consistent with the comment at `register.js:106`),
  so a steer is not seen as someone else's submit; the mod must track it itself like a deliver's stamp.
- **Abort** (Escape mid-tool, steer unseen): promise resolves `{drop: "the prompt was removed from the queue before it ran"}`,
  `turn.complete reason:"aborted"`, no Stop hook fires. A clean signal for Behavior 9.
- `origin.kind` for a leo steer via this path is `plugin`, not `composer`, so it can never be mistaken for human typing.

**Inbox socket** (`/tmp/cc-socks/<pid>.sock`, line `{"type":"user","message":{"role":"user","content":"..."}}`):

- Without `--settings crossSessionInbound: accept`: **silently dropped** (no hook, no output, nothing).
- With it: seen at the next tool boundary; mod `prompt.submit` hook fired *at drain* with
  `origin {kind:"peer"}, isMeta:true, turnId=<running>`; folded (`turn.step` idx 1); one Stop (`'DONE\n\nFIG'`);
  UPS fired at drain. No ack is written back. It works but is strictly weaker than `wait:false`: no ack, no
  call-time signal, needs a launch setting.

## Q3. Composer classification (`tmux/composer.go`)

Captures (`cap_busy_*` in the scratch dir, excerpts):

| State | Spinner (above box) | Composer row | Footer |
|---|---|---|---|
| busy, empty | `✳ Sprouting… (6s · ↓ 80 tokens)` | `❯ ` | `auto mode on (shift+tab to cycle) · esc to interrupt` |
| busy, steer queued | `✻ Sprouting… (17s · ↓ 80 tokens)` | `❯ Press up to edit queued messages` | same, with `esc to interrupt` |
| busy, draft typed | `✢ Creating… (7s · ↓ 80 tokens)` | `❯ half typed draft` | **no `esc to interrupt`** (just `auto mode on (shift+tab to cycle)`) |

Today `ClaudeComposerClassifier` returns `ComposerBusy` for all three, because `isClaudeStatusBusy` runs before the
content check, and `InjectIntoWith` refuses `ComposerBusy`. Required change:

1. Add a state `ComposerBusyEmpty` (live spinner above the box AND composer empty). Keep `ComposerBusy` for
   busy-with-draft, so busy-with-text still refuses. Compute busy and content independently:
   `busy := isClaudeStatusBusy(lines[:top])`, `empty := content=="" || isClaudePlaceholder(content) || isClaudeQueuedHint(content)`
   (and no non-blank rows below the composer line); return BusyEmpty / Busy / Empty / Draft accordingly.
2. Add `isClaudeQueuedHint`: `content == "Press up to edit queued messages"`. It is claude chrome, not user text;
   treating it as a draft would refuse a second steer, treating it as text-free is correct. (A second paste on top
   of a queued hint was not tested; rule 5 keeps leo to one unseen steer anyway.)
3. Do **not** key off the footer's `esc to interrupt`: it disappears when a draft exists.
4. `InjectIntoWith` takes an allow-busy-empty option (steer sends set it; follow-ups keep refusing both busy states).
   The paste-confirm loop is unchanged.
5. Other harness classifiers keep their `Busy` (steer is claude-only).

## Recommended delivery design

**Input path (bridged, preferred):** a new bridge `steer` command. The mod calls
`$.prompt.submit({ text, wait: false })` (add `asUser: true` if a bare, unframed message is wanted; framed is fine
and tells the model it came from the orchestrator). No composer, no paste lock, works over a human draft, origin is
`plugin`. Gate on claude version/feature (typings seen on 2.1.340; minimum version unknown, handle a rejected arg
as a refusal).

**Input path (unbridged fallback):** tmux paste + Enter using the BusyEmpty-allowed `InjectInto`.

**Ack signal:**
- tmux path: UPS for that text (fires at Enter, immediately). Spec Behavior 3 holds as written.
- bridged path: **do not use "promise resolved" or UPS as the ack.** Both happen at *enter* time, which can be as
  late as the end of the current tool call (minutes), long past the ack window, so a healthy queued steer would
  resolve `lost · undelivered` and be retried (duplicate steer). Ack `queued` when the mod has *called*
  `$.prompt.submit` (send the ack without awaiting it), and treat the later resolve as `entered`. Rejection or
  `{drop}` before that is the failure.

**Attribution rule:**
- *Folded:* next `turn.step` of the steered turn N (bridged) / a `queued_command` for the text in the transcript at
  Stop(N) (unbridged). The steer resolves with turn N's `turn.complete`/Stop. Return `steered into turn #N` at send time
  (N = the running turn recorded at call).
- *Drained:* `turn.complete(N)` without a fold. Bridged: the next `turn.start` is the steer's turn
  (register it in `pendingSubmits` with a stamp like a deliver; `takeTurnOwner` already routes it); the steer id
  resolves with that turn's complete. Unbridged: Stop(N) has no `queued_command` for the text, so expect a second
  Stop with **no preceding UPS**; that Stop's result is the steer's. Leo's turn tracking must accept a Stop with no
  open UPS-opened turn in this case.
- *Aborted/released/shutdown:* bridged `{drop: "the prompt was removed from the queue before it ran"}` and
  `turn.complete reason:aborted` map to `interrupted`.

## Spec requirements that need a change or note

- **Behavior 2:** premise confirmed, but the mechanism should be `wait:false` on the bridged path, not a tmux paste.
  tmux paste remains only the unbridged mechanism (and the paste lock/draft limits apply there).
- **Behavior 3 (ack = UPS observed): cannot be met on the bridged `wait:false` path** as worded (UPS fires at enter
  time, not call time). Reword: delivered = the bridge acked the steer command (or, unbridged, UPS observed).
- **Behavior 4:** meetable on both paths, with the rules above. Unbridged folded/drained detection needs the
  transcript read; hooks alone are ambiguous at the first Stop.
- **Behavior 8:** a tmux-pasted steer is indistinguishable from human typing (`origin: composer`) to the bridge's
  `prompt.submit` hook, so the pending-steer marker must suppress `record.Steered`. The `wait:false` path has origin
  `plugin` and needs no special handling.
- **Behavior 9:** explicit signal on the bridged path (above); the unbridged abort case (Escape with a queued paste)
  was not tested.
- Behaviors 1, 5, 6, 7 are leo-internal and not blocked by anything observed.
- Not verified: the daemon side of a new `steer` command, and a steer with an already-queued human message
  (`Press up to edit queued messages` already showing).
