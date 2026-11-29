# pi harness

Status: draft · 2026-11-29

## Goal

Add `pi` (the `@earendil-works/pi-coding-agent` CLI, ≥ 1.7.0) as a fourth harness. It must reach full parity with codex: scheduled tasks (oneshot), ephemeral agents, persistent tasks, and interactive `leo_dispatch` (reopen, adopt-on-restart, notify delivery).

## Out of scope

- Channels. pi has no channel-plugin concept, so `SupportsChannels()` is false.
- Approval cards. pi never prompts before tool use (it runs with full permissions by design), so it has no `AttentionHooker`.
- Auth. The user logs pi in themselves (`/login` or provider API keys), the same as claude and codex today. Leo stores no pi credentials.
- pi's `--mode rpc`. We use the shared `tmuxtui` driver (PR #107 model).

## Design

Add a new package, `internal/harness/pi/`, registered as `pi` with binary `pi`. Follow the opencode/codex adapters' structure.

**Launch (`Args`)**
- Interactive kinds run plain `pi` in the tmux pane. Oneshot runs `pi -p --mode json`, and `ParseEvents` reads its JSON event stream.
- Model is passed as `--model <provider/id>`, with format validation through `harness.ValidateModelFormat`.
- Effort is passed as `--thinking <level>`. `EffortValidator` accepts `off|minimal|low|medium|high|xhigh|max`.
- Leo's system context is passed as `--append-system-prompt` (the flag is repeatable).
- The turn extension is loaded with `-e <path>` (see below).
- A new session gets `--session-id <uuid>`, and the leo-generated ID is pinned through `SessionIDStore`. Resume uses `--session <uuid>`.
- `harness_options` is an empty strict struct, so unknown keys are rejected. Add options only when needed.

**Leo MCP tools**
- pi reads MCP servers from `<agent-dir>/mcp.json` with the format `{"mcpServers":{name:{command,args,env}|{url,headers}}}`.
- Leo injects its server per launch, through the same identity mechanism the other adapters use (token and agent name in env or args).
- If pi has no per-launch MCP path, Leo runs pi with `--agent-dir <state>/pi/<agent>/`: a per-agent overlay holding a generated `mcp.json` that merges the user's servers with leo's, with every other entry symlinked to `~/.pi/agent`.
- The plan's first step verifies which path works. Whichever it is, Leo never edits `~/.pi/agent/mcp.json`.
- Add pi's MCP `clientInfo.name` to `internal/mcp/harnesscaps.go`.

**Turn hooks (`TurnHooker`)**
- Ship a TypeScript extension, `leo-turns.ts`, embedded via `embed.FS` and written to leo state on launch. It POSTs to `/api/agent/hook` exactly as opencode's `leo-turns.js` does, using the same auth and payload shape.
- Event mapping:

  | pi event | Leo hook |
  |---|---|
  | `input` | UserPromptSubmit (prompt text included) |
  | `agent_settled{aborted:false}` | Stop (not `agent_end`: retries and queued work can follow it) |
  | `agent_settled{aborted:true}` | Interrupt |
  | `turn_end{outcome:"error"}` followed by settle | StopFailure |
  | `session_shutdown{reason:"quit"}` | SessionEnd |

- `session_start` reports `ctx.sessionManager.getSessionId()` so leo can confirm the pinned ID.

**Other capabilities**
- `TurnAborter`: Escape.
- `UsageAccounter`: the extension forwards `message_end.usage` (input, output, cacheRead, cacheWrite, reasoning, cost.total). If that proves awkward, parse the session JSONL at `<agent-dir>/sessions/--<cwd>--/*_<uuid>.jsonl`.
- `ReadOnlySandboxer`: `--tools read,grep,find,ls` (no bash, edit or write), used by the explore, plan and review roles.
- Readiness: the idle editor footer (model name and context-percentage line) is the ready signal. Prompts go in by bracketed paste plus Enter, which was verified.
- `SessionMover`/`Forker`: implement them if the consult/agent move paths require them for parity, using `--fork <id>`. Otherwise refuse with a clear error.

**Harness-name switches.** Add pi to each switch outside `internal/harness` that the harness-contract inventory lists:
- consult: interactive runtime, reopen, adopt, target, notify delivery
- `drain/busy.go`
- `procown`
- `web/caller.go`, `web/dispatch_mode.go`, `web/schema/options.go`
- `leomcp/migrate.go` (pi reads `AGENTS.md`)
- the e2e harness matrix

Prefer the adapter's capability interfaces to new string cases where one already exists.

**Known gotchas, to handle in the adapter**
- pi downloads `fd` on its first start unless it gets `--offline`. Leo does not pass `--offline`, but it documents the first-start download.
- Never redirect pi's stderr in the pane: it fails with `setRawMode ENOENT`.

**leo doctor**: warns when `pi` is missing or older than 1.7.0.

## Testing

- Unit tests assert the exact argv for each kind, model, effort and resume combination. Per the mocked-seam lesson, they assert argv rather than mocking it away.
- `schematest` checks the options schema.
- The extension event-to-hook mapping is tested with a recorded `events.jsonl` fixture.
- The e2e matrix gains pi, run against a fake OpenAI-compatible server through a pi `models.json` (the spike proved this works offline), covering oneshot, persistent agent and interactive dispatch with reopen.
- Live check before merge: one real dispatch on Evan's logged-in pi.

## Docs

Add a pi section to `docs/configuration/harnesses.md` covering install, auth (it's the user's job), model format, effort levels and the lack of approval prompts.
