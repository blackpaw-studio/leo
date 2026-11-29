# Antigravity (agy) harness

Status: draft · 2026-11-29

## Goal

Add Google's Antigravity CLI (`agy`, ≥ 1.5.20) as a harness, registered as `antigravity` with binary `agy`. It must reach full parity with codex: scheduled tasks (oneshot), ephemeral agents, persistent tasks, and interactive `leo_dispatch` (reopen, adopt-on-restart, notify delivery).

## Out of scope

- Channels (`SupportsChannels()` is false).
- Auth. The user signs agy in themselves, the same as claude and codex. Leo stores no Google credentials.
- Approval cards. agy has no notification or permission hook event, so there is no `AttentionHooker` in v1. Agents that need autonomy set `skip_permissions: true`.
- Headless `stream-json` drivers. We use the shared `tmuxtui` driver.

## Design

Add a new package, `internal/harness/antigravity/`, modelled on the codex adapter, which already manages a user-level hooks file.

**Launch (`Args`)**
- Interactive kinds run plain `agy`. Oneshot runs `agy -p --output-format json`, and `ParseEvents` reads `conversation_id`, the result text and `usage` from it.
- Model is passed as `--model <slug>` with format-only validation, since the slugs come from `agy models` and need auth. Effort is passed as `--effort`, which `EffortValidator` limits to `low|medium|high|xhigh|max`.
- Resume uses `--conversation <id>`. The ID is learned from the `SessionStart` hook's `conversationId` and stored through `SessionIDStore`, because agy has no flag for pinning an ID.
- `harness_options` (strict):
  - `mode`: one of `accept-edits|auto|plan`, passed as `--mode`.
  - `skip_permissions`: bool, passed as `--dangerously-skip-permissions`.
  - `add_dirs`: []string, each passed as `--add-dir`.

**Hooks and MCP: a leo-managed agy plugin**
- agy reads hooks and MCP servers only from global config or plugins. Workspace `.agents/hooks.json` loads only inside a git repo, and workspace MCP config is undocumented and didn't load in the spike. Leo therefore installs and maintains one agy plugin (`leo`) containing a `plugin.json`, a `hooks.json` and an `mcp_config.json`, the way the codex adapter maintains `~/.codex` hooks.
- The plugin is installed or updated idempotently at agent launch, and only when its content hash changes.
- Each hook command is `leo hook antigravity <event>`. It exits 0 and prints `{}` when the leo env (token, agent ID) is absent, so the user's own agy sessions are unaffected.
- The MCP entry is a stdio `leo mcp-server`, and its identity comes from env inherited from the agy process.
- The plan's first step verifies two things:
  - that agy's stdio MCP servers inherit the parent env;
  - that a plugin's hooks fire outside git repos.
- If either fails, the fallback is a per-launch `HOME` overlay holding a generated `~/.gemini/config/{hooks,mcp_config}.json`. That fallback needs a check that keyring auth still resolves, which `HOME` affects. Step 1 picks between the plugin and the overlay and records the evidence.
- Event mapping (all events carry `conversationId` and `lastUserInput`):

  | agy event | Leo hook |
  |---|---|
  | `SessionStart` | report the conversation ID |
  | `PreInvocation` | UserPromptSubmit, with `lastUserInput` as the prompt |
  | `Stop` with `fullyIdle:true` and no error | Stop |
  | `Stop` whose `terminationReason` means user abort | Interrupt (the exact value is recorded in step 1) |
  | `Stop` with `error` set | StopFailure |

  A `Stop` with `fullyIdle:false` is ignored, because background work is still running. Hook stdout is always valid JSON (`{}`).

**System context.** agy has no system-prompt flag. Deliver leo's system context through leo's MCP server `instructions`, if agy surfaces them; step 1 verifies this. If it doesn't, drop it the way opencode does and document that.

**Other capabilities**
- `TurnAborter`: Escape. Step 1 verifies the key.
- `UsageAccounter`: per-turn usage from the transcript (`transcriptPath` arrives on every hook) if it carries usage, otherwise from oneshot JSON only.
- `ReadOnlySandboxer`: `--mode plan`, plus a plugin `PreToolUse` hook that returns `deny` for write and shell tools when `LEO_READONLY=1` is set.
- Readiness profile: recognises the signed-in idle screen and the startup dialogs, captured live in step 1. The "not signed in / Select login method" screen is a launch failure with an actionable message ("run `agy` once and sign in"), not something leo dismisses.

**Harness-name switches.** Add antigravity to each switch that the pi spec lists:
- consult runtime, reopen, adopt, target, notify
- drain/busy
- procown
- web caller, dispatch_mode, schema
- leomcp migrate (agy reads `AGENTS.md`/`GEMINI.md`)
- harnesscaps (agy's MCP `clientInfo.name`)
- the e2e matrix

Prefer the adapter's capability interfaces where one already exists.

**leo doctor** warns when:
- `agy` is missing or older than 1.5.20;
- the binary carries `com.apple.quarantine`, which makes the Homebrew cask hang silently in `_dyld_start`; the fix is `xattr -dr com.apple.quarantine` on the Caskroom path;
- agy isn't signed in, if a cheap non-interactive check exists.

## Testing

- Unit tests assert argv for every kind and option combination, check the schema with `schematest`, check that plugin generation is idempotent (hash-gated rewrite), and map hook payloads to leo events from recorded stdin fixtures captured in step 1.
- e2e: gated on `LEO_E2E_ANTIGRAVITY=1` with a signed-in agy, because no offline fake provider is known. Step 1 tries `GOOGLE_GEMINI_BASE_URL` with API-key mode against a fake server; if that works, the gate goes away. The run covers oneshot, persistent agent and interactive dispatch with reopen.
- Live check before merge: one real dispatch on Evan's signed-in agy.

## Docs

Add an Antigravity section to `docs/configuration/harnesses.md` covering install, the quarantine gotcha, sign-in, options, the missing approval cards, and the system-context caveat.
