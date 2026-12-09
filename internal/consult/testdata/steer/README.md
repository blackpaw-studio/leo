# Steer fixtures

Captured live from a throwaway Claude Code 2.1.340 (private tmux server, a
temp `--settings` hook logger, no leo daemon). Each `*.jsonl` is one scenario:
a `meta` row, the hook payloads in arrival order (`kind: hook`, `ms` relative
to the first hook), and a trimmed transcript excerpt (`kind: transcript`, file
order). Session ids, paths and prompt ids are replaced (`prompt-N` is stable
within a file). A steer is a message pasted into the composer mid-turn.

| File | Scenario | What it shows |
|---|---|---|
| `folded.jsonl` | steer during a tool call | UPS fires at submit with the running turn's `prompt_id`; one Stop; transcript has `queue-operation remove (absorbed_mid_turn)` and a `queued_command` attachment |
| `drained.jsonl` | steer, turn ends before a tool boundary | UPS at submit carries turn N's `prompt_id`; Stop #1 (N); Stop #2 has a **new** `prompt_id` and **no UPS before it**; transcript has `dequeue` plus a plain user line, no `queued_command` |
| `queued-human.jsonl` | steer pasted over an already-queued human message | both fold at the same boundary, each UPS carries N's `prompt_id`, two `queued_command` attachments, one Stop |
| `escape-queued.jsonl` | Escape (interrupt) with a steer queued | the tool call is interrupted, the steer is **not dropped**: it runs as the next turn (`dequeue`, new `prompt_id`), its Stop follows with no second UPS |

## prompt_id answers

- A steer's UPS carries the **running turn's** `prompt_id` (not its own), in all four scenarios.
- A drained steer's Stop #2 carries a **new** `prompt_id`, the one the transcript's drained user line has. That id never appears on a UPS.
- Folded or drained cannot be told from hooks at Stop(N); the transcript can: folded has a `queued_command` attachment for the text, drained has `dequeue` + a user line.
- Unbridged abort: Escape mid-tool with a steer queued drains the steer as the next turn (second Stop, new `prompt_id`, no UPS before it).
