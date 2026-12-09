# Dispatch steering: live check (plan step 13)

Branch `feat/dispatch-steer` @ 9183a853, 2026-12-08. Isolated daemon: `LEO_HOME=/tmp/leolive`, port 8381, private tmux
server, scrubbed env, claude **haiku** (claude 2.1.340). Driven only by `./bin/leo dispatch run|send|show|list --config`.
No product code edited; no production service touched.

**Unbridged setup.** There is no per-template bridge knob: the bridge is per daemon, gated on `web.enabled` plus the
claude version probe (`bridgemod.Launcher.Capable`). The unbridged phase restarted the test daemon (by PID) with a
`claude` shim first on PATH that answers `--version` with `1.0.0` (below the mods minimum) and otherwise execs the real
claude, so launches go the legacy (paste) way. The CLI prints no "steered into turn #N" text (only the MCP tool does);
the `steered_into` / `steer_fate` fields of `dispatch show` are the evidence below. The CLI's second column was `true`
for bridged steers and `false` for unbridged ones.

| # | Case | Bridged | Unbridged |
|---|------|---------|-----------|
| 1 | 3x `sleep 15`, steer "also say BANANA" (sent ~10 s in bridged, ~6 s unbridged) | PASS | PASS |
| 2 | no-tool essay, steer "end with KUMQUAT" at ~3 s | PASS (drained) | PASS (drained) |
| 3 | second steer while one is unseen | not reproducible (see note) | PASS (refused) |
| 4 | steer over a typed draft | PASS (draft survives) | PASS (refused, transient) |
| 5 | idle follow-up afterwards | PASS | PASS |
| 6 | Escape with a steer queued | n/a | PASS (drains as next turn) |

## Evidence

**Case 1, bridged** (`d-3d2e2274eb2d`): `send` -> `d-3d2e2274eb2d#2`. Output `BANANA\nDONE`.
```
#1  steer=-          outcome=finished  text="BANANA\nDONE"
#2  steer=true steered_into=d-3d2e2274eb2d#1 steer_fate=folded outcome=finished text="BANANA\nDONE"
notifications: #1 "[leo] dispatch ...#1 (c1b) done · active 0:58 · covers steer d-3d2e2274eb2d#2"
               #2 "... done · active 0:58"          (both suppressed: the caller blocked in `dispatch run`)
```
One Stop (single `ended_at` 22:37:28.31 on both turns). Only the folded turn's notice carries `covers steer`;
the notice for #2 is the leo_wait-able per-id one. The caller's own notification count is one.
**Unbridged** (`d-4a8717650db1`): identical shape, `#2 folded -> #1`, text `BANANA\nDONE`.

**Case 2, bridged** (`d-7a5b81ad2cc8`): `#1 finished` (essay), `#2 steer=true steered_into=#1 steer_fate=drained
finished`, text ends `KUMQUAT`. **Unbridged** (`d-253a25cf89fc`): same, `drained`, text ends `KUMQUAT`.

**Case 3.** Unbridged (`d-3bd7001b156f`), two sends fired together during `sleep 15`:
```
s1: d-3bd7001b156f#2 false
s2: Error: daemon: a steer is already pending; wait and retry
```
Result: `#2 folded`, text `DONE`. The final text lacks ALPHA because haiku said it as mid-turn text
(transcript 22:42:38: `ALPHA / I'm still on the sleep sequence...`) and the Stop's text is only the last message;
the steer was delivered as a `queued_command` attachment and absorbed at the tool boundary (`remove ... absorbed_mi...`).
Bridged (`d-42d93e32f17d`): the same parallel pair was **both accepted** (`#3`, `#2`), both `folded` into #1 with
`ALPHA BETA` in the result. Over the bridge the ack is near-instant, so the "unseen" window is too short to hit from
the CLI; the refusal is only demonstrated on the paste path. Not a defect, but the bridged refusal is unexercised live.

**Case 4.** Bridged (`d-c32f52059c9a`): draft `my typed draft text` typed with `send-keys -l`; after the steer the pane
still showed `❯ my typed draft text`, and again after the turn finished, with `⏺ PAPAYA / DONE` in the output
(`#2 folded`). Unbridged (`d-ff8d7b61f3f7`): 
```
Error: daemon: composer holds a draft; wait and retry: composer busy: pane %4 (tty /dev/ttys028) in leo-dispatch:5
#2 steer=true outcome=rejected
```

**Case 5.** After clearing the draft (C-u) a plain `send` to the idle dispatch ran as `#3 finished "FOLLOWUP"`, not a
steer, in both modes (bridged `d-c32f52059c9a#3`, unbridged `d-ff8d7b61f3f7#3`). (A stray `send "x"` to idle
`d-4a8717650db1` was my own slip; it ran as an ordinary follow-up and is irrelevant.)

**Case 6** (`d-981f533b0640`, unbridged, `sleep 20` x3). Steer sent; pane showed it queued:
```
❯ also say GUAVA
  ⎿  Queued · ctrl+x ctrl+s to send now
✽ Brewing… (7s · ↓ 85 tokens)
```
After Escape:
```
  ⎿  $ sleep 20
  ⎿  Interrupted · What should Claude do instead?
❯ also say GUAVA
⏺ GUAVA
```
Records: `#1 interrupted ("...sent into this turn (#2) ran as the next turn")`, `#2 steer=true steered_into=#1
steer_fate=drained finished "GUAVA"`. Outcome as expected. Side effect to know: claude restored the interrupted
original text into the composer afterwards (`❯ say DONE`), i.e. a draft that blocks the next steer/follow-up until cleared.

## Not covered / notes
- Plan's "`leo_interrupt` with the steer unseen -> interrupted" (bridged) was not in this brief's case list and was not run.
- Bridged "second steer refused" could not be provoked (see case 3).
- `daemon.log` held only `Starting supervised mode...` for both phases: no errors or warnings.
- Unbridged mode was forced via the version shim, not a template setting; the shimmed claude still ran the real binary.
