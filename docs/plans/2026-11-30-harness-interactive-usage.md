# Plan: interactive usage for pi, antigravity, opencode

The leoterm request, approved by Evan: interactive agents and interactive dispatches on pi, agy and opencode report `agent_usage` and `usage_invocations` the way claude and codex already do. The new fields are additive only, because leoterm consumes this JSON.

Approach: one generic poller over a new optional harness interface, `InteractiveUsageReader`, with a small reader per harness. The same reader fills dispatch `usage_invocations`. The codex poller stays as it is. The sink is keyed by source so the two pollers can't overwrite each other.

## Data sources
- **pi**
  - Session JSONL lives at `<agentDir>/sessions/<cwd-slug>/<ISO-ts>_<sessionId>.jsonl` (verified live 2026-11-30). Leo's overlay symlinks `sessions/` (pi/overlay.go:66, paths.go:21-49).
  - Assistant `message` lines carry `message.model` and `message.usage{input,output,cacheRead,cacheWrite,reasoning,totalTokens,cost{...,total}}`.
  - `pi/usage.go` already folds these lines and dedupes on `timestamp|responseId`.
  - The session id comes from the extension's `session_start` (extension/leo-turns.ts:33-47, driver.go:90-110).
  - Real sample: `/tmp/pifix/pi-session-sample.jsonl`. Sanitize it before committing as a fixture: it contains a system prompt and local paths.
- **agy**
  - Transcript at `~/.gemini/antigravity-cli/brain/<conversationId>/.system_generated/logs/transcript_full.jsonl`.
  - `PLANNER_RESPONSE` steps carry `input_tokens`, `output_tokens`, `created_at`. `antigravity/usage.go:10-19` parses them and dedupes on `step_index`.
  - The conversation id is under `~/.gemini/leo/sessions/<hex(name)>` (plugin.go:89-96). There is no cost and no cache split.
- **opencode**
  - Interactive runs have no server and no JSON stream. Usage lives in `~/.local/share/opencode/opencode.db`, in `part.data` rows with `type:"step-finish"` holding `tokens{input,output,reasoning,cache{read,write}}`; `message.data.modelID` gives the model.
  - Cost is 0 there, so drop it rather than report $0.00.
- **Plumbing**
  - `SetHarnessUsage(map)` replaces the whole map (bridgefeed.go:762, codexpoller.go:43).
  - The codex lister hardcodes "codex" (web/codex_usage.go:40-42).
  - Interactive invocations begin only for claude (usage_live.go:147, usage_bridge_tokens.go:140).
  - reopen.go:170 appends an empty invocation in every mode, which is the likely cause of the `[{}]` seen live on pi.

## Steps (each starts from a failing test)
1. **Keyed sink.** Change bridgefeed.go to `SetHarnessUsage(source, map)`; codex passes "codex".
   - Test: harnessusage_test.go, "a second source does not erase codex agents".
2. **Interface and JSONL tail.** In `internal/harness/usage.go`:
   - `InteractiveUsageReader{ InteractiveUsage(ctx, UsageRef, since time.Time) (InteractiveUsage, error) }`.
     - `UsageRef` holds session id, workspace, agent dir and env.
     - `InteractiveUsage` holds usage, model and the last turn's input tokens.
   - A shared JSONL reader over an injected `fs.FS`: resumes from an offset, skips a partial last line, filters entries to `ts >= since`.
   - Test: harness/usagetail_test.go.
3. **pi reader.** Glob `sessions/*/*_<id>.jsonl` under the resolved agent dir and reuse the existing accumulator; take the model from `message.model`.
   - Test: pi/usage_interactive_test.go, using the sanitized real fixture.
4. **agy reader.** Build the path from the conversation id and reuse the existing accumulator.
   - Test: antigravity/usage_interactive_test.go, using a sanitized real transcript.
5. **opencode reader.**
   - Open the DB read-only with the repo's existing SQLite driver.
   - Sum `step-finish` parts for the session with time ≥ since, deduped by part id.
   - Skip incomplete messages. On any read or schema error, return "unknown" and leave the record untouched.
   - Test: opencode/usage_interactive_test.go, against a temp DB built from the real DDL.
6. **Generic poller.**
   - New `internal/observe/harnesspoller.go` using the codex option pattern (`Now`, `NewTicker`), 10 s interval.
   - Session usage = reader with zero `since`. Incarnation usage = reader with `since = StartedAt`. Reset when the session id changes.
   - New `web/harness_usage.go` lister, wired next to codex at consult_runtime.go:179.
   - Test: harnesspoller_test.go with a fake reader and fake ticker, no sleeps.
7. **Dispatch `usage_invocations`.**
   - Reader harnesses begin an invocation when an interactive turn is delivered, and apply `reader(ref, since=invocationStart)` on each Stop and at settle.
   - reopen.go:170 appends only when the harness has a usage source.
   - Tests in consult/usage_interactive_test.go: "interactive pi turn records tokens" and "reopen without a source records no {}".
8. **Docs.**
   - api-clients.md:150-180 Harness column: session/incarnation tokens for all three; model for pi and opencode; no `context` or `rate_limits`.
   - dispatches.md:535-541 to match.
9. **Gate.**
   - `make test`, `make lint`, and `env -i … TMUX_TMPDIR=$(mktemp -d) make e2e`.
   - Live check (done by the orchestrator): an isolated daemon, one interactive dispatch per harness, with non-empty usage.

## Orchestrator decisions
- A small named clock-skew tolerance (e.g. 2 s) on `since` filters.
- `context` stays nil for all three; rate limits are unavailable.
- Folding codex into the generic poller is a follow-up, out of scope.
- Accepted risk: opencode's SQLite schema is internal to opencode. Fail soft and let `leo doctor` stay silent.
