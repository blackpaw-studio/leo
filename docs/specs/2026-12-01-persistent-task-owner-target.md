# Persistent tasks target their owner agent

Status: approved (Evan, 2026-12-01)

## Problem

A `runtime: persistent` task can only inject into (a) the agent named after an
explicit `template:`, or (b) an implicit agent named after the task. To have
cron prompts land in an existing long-lived agent (e.g. `marketing`,
`bkwaterfront`), operators must create a template whose name equals the agent
name, purely so tasks can say `template: <name>`.

## Decision

Reuse the existing task field `owner:`. On a persistent task, `owner: <agent>`
means "run inside that agent". Today `owner` only selects the Leo Chat thread;
on a persistent task any owner other than the executing agent is incoherent,
so this removes a contradiction rather than adding a concept.

## Behavior

| runtime    | template | owner | target                                            |
|------------|----------|-------|---------------------------------------------------|
| persistent | set      | unset | template's agent (unchanged)                      |
| persistent | unset    | unset | implicit agent named after task (unchanged)       |
| persistent | unset    | set   | **existing agent named `owner`** (new)            |
| persistent | set      | set   | allowed only if owner == template's agent name; else validation error |
| oneshot    | any      | any   | unchanged; owner = chat thread only               |

Owner-targeted firing:
- Agent running → inject into its FIFO queue exactly like a template target
  (same queue, same `queue_max`, same completion/Stop-hook path).
- Agent known but suspended/stopped → resume it from its stored spawn record
  (the same path `leo agent resume` / auto-resume-on-message uses), then inject.
- No agent by that name → the firing fails with a clear error
  ("persistent task X: owner agent Y does not exist"), recorded in history and
  surfaced via `notify_on_fail`. Never synthesize or spawn a new agent.
- Remote owners (`agent@host`) are rejected at validation for persistent tasks.

Validation (`Config.Validate` / `leo validate`):
- Persistent + owner + template mismatch → error.
- Task `channels:` subset check: skip for owner targets (the agent's channels
  are runtime state, not config); document this.
- Persistent-task `workspace`/`model`/`channels` fields set alongside an owner
  target are ignored for targeting; warn (not error) when set, since the
  agent already has its own.

Chat output: an owner-targeted persistent task posts to the owner's thread
(which is now also the executing agent) — same as the template case.

## Compatibility

No live config changes behavior (no persistent task here sets `owner`).
External configs with persistent + `owner` + no `template` would change from
implicit-agent to owner-agent; call this out in the release notes. No
migration code.

## Surfaces to update

- Config resolution (`ResolveTaskTarget` or equivalent), runner, daemon
  ensure-exists path.
- Web UI / config schema help text for `owner`.
- `docs/configuration/persistent-tasks.md`, `config-reference.md`, and the
  `leo_skill` ops docs if they describe task targeting.

## Out of scope

- Migrating the live marketing/bkwaterfront/trader tasks to `owner:`
  (follow-up, Evan's call).
- Removing templates.
