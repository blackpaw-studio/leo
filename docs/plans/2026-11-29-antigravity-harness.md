# Antigravity (agy) harness: implementation plan

Spec: `docs/specs/2026-11-29-antigravity-harness.md` (source of truth if this plan disagrees).
Branch: one feature branch off `main`. Commit after each step. Tests come first: write the failing test, watch it fail, then implement.

## Facts that shape the plan (from codebase exploration)

- **No `leo hook` command today.** Codex hooks call `leo dispatch report` and `leo dispatch context` (`internal/cli/dispatch.go:321`, `dispatch_context.go:26`). The daemon consumes **Claude-shaped** payloads: `hook_event_name`, `session_id`, `prompt`, `last_assistant_message`, `error` (`internal/web/handlers_attention.go:20-43`, events handled at :122-188).
  - The new `leo hook antigravity <event>` is therefore a translator: agy stdin → Claude-shaped payload → the existing `reportDispatch` / `reportAttention`.
- **agy's Stop payload has no final assistant text.** The dispatch result has to come from `transcriptPath`.
- **`tmuxtui.Driver.AbortTurn` sends Escape then Ctrl-C** (`tmuxtui.go:122`). If Ctrl-C quits agy, Step 1 has to show it.
- **Busy and notify detection switch on per-harness composer classifiers** in `internal/tmux` (`drain/busy.go:47`, `consult/notify_deliver.go:51`). agy needs `tmux.AntigravityComposerClassifier`.
- **Session-ID discovery is `tmuxtui.Config.DiscoverIDFn`** (`tmuxtui.go:42`), which polls in the background after Start/Inject. Agents carry `LEO_PROCESS_NAME`; dispatches carry `LEO_DISPATCH_ID` + `LEO_CONFIG`.
- **`leo doctor` has no per-harness checks** (`internal/cli/doctor*.go`). The agy checks are new code.
- **agy docs are embedded in the binary**, not shipped as files. An extracted copy is at `/private/tmp/agyspike.WnVDKc/bin.strings` (Hooks, Plugins, Stop Contract).
  - Plugins live at `~/.gemini/config/plugins/<name>/` and install with `agy plugin install <dir>`. Plugin MCP servers are namespaced `<plugin>_<server>`.
  - `terminationReason` values: `NO_TOOL_CALL`, `USER_CANCELED`, `ERROR`, …
  - `PreToolUse` can return `{"decision":"deny"}`. Shell tool name: `run_command`.
  - Sign-in check: `agy models` reports "Please sign in".
  - API-key mode: `GEMINI_API_KEY` + `GOOGLE_GEMINI_BASE_URL` + `~/.gemini/settings.json {"modelProvider":"gemini"}`.

## Step 1: live verification (no repo code; records evidence and fixtures)

**Setup.** Never touch the real `~/.gemini`, and never use the leo or default tmux socket.

```sh
S=$(mktemp -d /tmp/agyplan.XXXX); H=$S/home; mkdir -p $H/.gemini
agyi() { env HOME=$H "$@"; }
```

- `$S/probe.sh` appends `event`, the full stdin, and `env | grep -E '^(PROBE_|LEO_)'` to `$S/hooks.log`, then prints `{}`.
- `$S/probe_mcp.py` is a stdio MCP server run with `python3 -I`. It:
  - logs its env to `$S/mcp.env`;
  - returns `serverInfo` plus `instructions: "SENTINEL-INSTR-42"`;
  - logs the client's `clientInfo.name`;
  - exposes one tool, `probe`.
- `$S/fakegemini.py` listens on 127.0.0.1. It logs every request body to `$S/fake.log` and answers `:generateContent` / `:streamGenerateContent` with fixed text plus `usageMetadata`. A switch makes it return 500.

| # | Check | Command(s) | Pass criterion → decision | Sign-in? |
|---|---|---|---|---|
| 1a | Fake endpoint (decides the e2e gate) | `echo '{"modelProvider":"gemini"}' > $H/.gemini/settings.json; agyi GEMINI_API_KEY=fake GOOGLE_GEMINI_BASE_URL=http://127.0.0.1:$P agy -p "hi" --output-format json` | `fake.log` gets a request and stdout is JSON → drop the `LEO_E2E_ANTIGRAVITY` gate, and run 1b–1h against the fake. On failure, 1b–1h need Evan to sign in **inside `$H`** (`! env HOME=<H> agy`), which keeps the real `~/.gemini` clean. | no |
| 1b | Plugin installs | Build `$S/plugin/leo/{plugin.json,hooks.json,mcp_config.json}` with all 6 events → `probe.sh`, MCP → `probe_mcp.py`. Then run `agyi agy plugin validate $S/plugin/leo --strict --json`, `agyi agy plugin install $S/plugin/leo`, `agyi agy plugin list --json`, `agyi agy mcp list`, and `ls -la $H/.gemini/config/plugins/leo`. | Validate is clean and the plugin is listed. Record whether install **copies or links**, which decides what the hash gate compares. Record the `config.json` enable entry. | no |
| 1c | Plugin hooks fire **outside a git repo**; hooks inherit env | `cd $(mktemp -d) && agyi PROBE_X=1 <fake env> agy -p "run the shell command: echo hi" --dangerously-skip-permissions --output-format json` | `hooks.log` shows SessionStart, PreInvocation, PreToolUse(`run_command`), PostToolUse and Stop, all carrying `PROBE_X=1`. Copy each stdin into `internal/harness/antigravity/testdata/hooks/<event>.json`. | no (1a ok) |
| 1d | MCP env inheritance + `clientInfo.name` + `instructions` | Same run as 1c, then check `$S/mcp.env` for `PROBE_X`, and `grep SENTINEL-INSTR-42 $S/fake.log` (in sign-in mode, ask the model to quote any server instructions). | Env present → **plugin design holds**; record `clientInfo.name` for harnesscaps. Sentinel present → system context goes through MCP `instructions`; otherwise drop it (opencode-style). | no (1a ok) |
| 1e | PreToolUse `deny` under the read-only flag | Point `probe.sh` at a variant that prints `{"decision":"deny","reason":"read-only"}` for `run_command` and for the write tool; run `agy -p "create file x.txt" --mode plan`. | The tool is blocked and x.txt does not exist. Record the real **write tool name(s)** from `toolCall.name`. | no (1a ok) |
| 1f | TUI screens, Escape, Ctrl-C, resume | Start with `tmux -L agyplan new -d -s p -x 200 -y 50 "env HOME=$H <fake env> agy"`. Capture `tmux -L agyplan capture-pane -p -t p` at each of: first launch (dialogs), idle, busy mid-turn, after Escape mid-turn, after Ctrl-C at idle. Then relaunch with `agy --conversation <id>`. Finish with `tmux -L agyplan kill-server`. | Save the captures to `internal/tmux/testdata/antigravity_*.txt`. Stop after Escape gives `terminationReason` (expect `USER_CANCELED`). Ctrl-C at idle must **not** exit; if it does, Step 7 adds a key override. Resume shows the old conversation. | no (1a ok) |
| 1g | Not-signed-in screen + doctor check | Fresh `H2` with no key: start `env HOME=$H2 agy` in tmux and capture the pane. Then run `env HOME=$H2 agy models; echo $?` and `agy --version`. | Save `antigravity_signin.txt`. Record the exit code: non-zero means a cheap sign-in check exists for doctor. | no |
| 1h | Oneshot JSON, error Stop, transcript | Run `-p --output-format json`, once ok and once with the fake returning 500. Keep stdout and stderr, plus `cat` of `transcriptPath` from the Stop stdin. | Save `testdata/oneshot_ok.json`, `oneshot_err.json`, `transcript.jsonl` and `hooks/stop_error.json`. Record where `conversation_id`, the result text and usage sit, whether the transcript carries usage, and how to get the final assistant text from it. | no (1a ok) |
| 1i | **Overlay fallback** (only if 1c or 1d fails): keyring under a HOME overlay | Evan signs in under the real HOME. Build an overlay `$S/ov` that symlinks `Library` and `.gemini/oauth_creds.json` and has its own `.gemini/config/{hooks,mcp_config}.json`, then run `env HOME=$S/ov agy models`. | Models listed → use the overlay. Otherwise stop and raise it with the orchestrator. | **YES** |
| 1j | Real sign-in parity | Repeat 1c and 1f once, signed in, in `$H`. | Same results as with the fake endpoint. | **YES** |

**Deliverable:**
- Append `## Step 1 evidence` to this plan: the decision (plugin or overlay), the exact `terminationReason`, `clientInfo.name`, the write tool names, the install copy/link mode, the sign-in exit code, and whether the fake endpoint works.
- Commit the testdata fixtures.
- If 1a fails and Evan hasn't signed in, do 1b, 1g and 1i-prep, then mark 1c–1f, 1h and 1j **blocked on sign-in**.

## Step 2: package skeleton, registry, options, model and effort

- **Files:**
  - `internal/harness/antigravity/{antigravity.go,options.go,main_test.go,options_test.go,effort_test.go}`
  - register where codex registers (`internal/harness/registry.go`)
- **Interfaces:** `Harness`: `Name()="antigravity"`, `Binary()="agy"`, `SupportsChannels()=false`, `SupportsKind` true for agent and task. Also `EffortValidator`.
- **Options:** strict `Options{Mode string; SkipPermissions bool; AddDirs []string}` with keys `mode` (`accept-edits|auto|plan`), `skip_permissions` and `add_dirs`.
- **Failing tests first:**
  - `schematest.Run(t, Antigravity{}, optionKeys, nil)`
  - unknown key / bad mode / mistyped value rejected
  - `ValidateModel` uses `harness.ValidateModelFormat`
  - `ValidateEffort` accepts exactly the five values
  - `registry_test` lists `antigravity`
- **Verify:** `go test -race ./internal/harness/...`

## Step 3: argv (Args, SessionArgs, InteractiveResumer)

- **Files:** `antigravity.go`, `args_test.go`.
- **Argv by kind:**
  - Interactive (agent): `agy [--model m] [--effort e] [--mode x] [--dangerously-skip-permissions] [--add-dir d]… [--conversation id]`.
  - Task: `agy -p --output-format json … <prompt>`.
  - Use `spec.AddDirs` together with `Options.AddDirs`, deduped and in order.
  - Opening prompt: tmuxtui injects it (`SessionHandle.OpeningPrompt`).
- **Session:** `SessionArgs(resume)` = `--conversation <id>`; `SessionPinned` → error, since agy can't pin. `InteractiveResumeArgs` strips any existing `--conversation`/`-r` and appends the new one.
- **Failing tests first:** a table asserting **exact argv** for each kind × each option × resume, and pinned→error. Copy the shape of the codex `TestArgs*` tests, including "TMUX excluded from env".
- **Verify:** `go test -race ./internal/harness/antigravity/`

## Step 4: ParseEvents + UsageAccounter

- **Files:** `parse.go`, `usage.go`, tests against the 1h fixtures.
- **Behavior:** `ParseEvents` reads `conversation_id`, the result text, `usage`, and the error/`finished_reason`. `UsageAccounter` parses transcript lines if 1h showed usage in them; otherwise it parses only the oneshot JSON.
- **Failing tests first:** `TestParseEventsOK`, `TestParseEventsError`, `TestParseEventsSkipsGarbage`, `TestUsageFromTranscript` (or `…FromOneshot`).
- **Verify:** `go test -race ./internal/harness/antigravity/`

## Step 5: the leo agy plugin (InteractivePreparer)

- **Files:** `plugin.go`, `plugin_test.go`.
- **Generate** `plugin.json`, `hooks.json` and `mcp_config.json`:
  - Each hook command is `<leoBin> hook antigravity <Event>` for SessionStart, PreInvocation, Stop and PreToolUse (matcher `*`, for read-only deny).
  - MCP is a stdio `<leoBin> mcp-server` with no baked identity; identity comes from inherited env (1d).
- **Install:**
  - The content hash is stored next to the staged dir under the agy config dir derived from `env["HOME"]`, never from `os.Getenv`.
  - Install only when the hash changes, via an injected exec seam that runs `agy plugin install <stagedDir>`.
  - Serialize installs with a package mutex (codex `hooks.go:52`).
- **Hooks that need no plugin:** `TurnHooks` returns no extra args; the hooks live in the plugin. If the overlay won in Step 1, the same generator writes `$overlay/.gemini/config/{hooks,mcp_config}.json` and `Env()` sets `HOME`.
- **Failing tests first:**
  - the generated JSON matches a golden file
  - `agy plugin validate`-shaped fields are present
  - a second `PrepareInteractive` with unchanged content runs **no** exec (seam counts calls)
  - a changed `leoBin` reinstalls with the exact argv
  - a concurrent-call test
  - writes stay under `t.TempDir()` HOME
- **Verify:** `go test -race ./internal/harness/antigravity/`; one manual `agy plugin validate` on the generated dir.

## Step 6: the `leo hook antigravity <event>` translator

- **Files:** `internal/cli/hook.go` (new Cobra cmd, wired in `root.go`), `internal/cli/hook_antigravity_test.go`. Put the pure mapping in `internal/harness/antigravity/hookmap.go` so it can be unit-tested.
- **Without leo env:** with neither `LEO_DISPATCH_ID`+`LEO_CONFIG` nor an agent identity set, print `{}` and exit 0.
- **Mapping:**

  | agy event | Claude-shaped payload |
  |---|---|
  | `SessionStart` | `SessionStart` with `session_id`=conversationId; also write the ID file (Step 7) |
  | `PreInvocation` | `UserPromptSubmit`, `prompt`=`lastUserInput` |
  | `Stop` `fullyIdle:true`, no error | `Stop`, `last_assistant_message` read from `transcriptPath` |
  | `Stop` with `terminationReason`==value from 1f | `Interrupt` |
  | `Stop` with `error` set | `StopFailure`, `error` |
  | `Stop` `fullyIdle:false` | dropped |

  The translated payload is posted through the existing `reportDispatch` / `reportAttention`.
- **PreToolUse:** when `LEO_READONLY=1` and the tool name is in the write/shell set from 1e, print `{"decision":"deny","reason":…}`; otherwise print `{}`.
- **Stdout** is always valid JSON, even when the report fails (log to stderr).
- **Failing tests first:**
  - table: fixture stdin → expected translated payload (`hooks/*.json` from 1c/1f/1h)
  - no-env → `{}`
  - report failure → still `{}`, exit 0
  - read-only deny and allow
- **Verify:** `go test -race ./internal/cli/ -run Hook ./internal/harness/antigravity/`

## Step 7: driver (readiness, session-ID discovery, abort, sign-in failure)

- **Files:**
  - `internal/harness/antigravity/driver.go`, `driver_test.go`
  - `internal/tmux/composer_antigravity.go`, `composer_antigravity_test.go` (fixtures from 1f/1g)
- **`Driver()`** returns `tmuxtui.New(Config{…})`:
  - `Probe`: a marker plus `ProbeClassifier` for the idle screen; dismiss the startup dialogs captured in 1f.
  - `RecoverFn`/`PreLaunchFn`: the sign-in screen → launch error "agy is not signed in: run `agy` once and sign in".
  - `RefreshArgsFn`: rewrites `--conversation` from the stored ID.
  - `DiscoverIDFn`: reads the ID file that the SessionStart hook writes, under the agy config dir keyed by `LEO_PROCESS_NAME` / `TmuxSession`.
- **Abort:** if 1f showed Ctrl-C quits agy, add a minimal `AbortKeys` field to `tmuxtui.Config` (default unchanged) and set Escape only.
- **Failing tests first:**
  - classifier: idle, busy and dialog fixtures → Empty, Busy and Dialog
  - sign-in fixture → launch failure with that message
  - `DiscoverIDFn` reads the file
  - `RefreshArgs` replaces the stale ID
  - abort sends the exact key argv (stub the tmux seam; macOS CI has no tmux)
- **Verify:** `go test -race ./internal/harness/antigravity/ ./internal/tmux/ ./internal/harness/tmuxtui/`

## Step 8: ReadOnlySandboxer + system context

- **Files:** `readonly.go`, `antigravity.go` (`Env`), tests.
- **Read-only:** `SupportsReadOnlySandbox()=true`. When `spec.ReadOnly` is set, argv forces `--mode plan` (overriding the `mode` option) and `Env` sets `LEO_READONLY=1`.
- **System context:**
  - If 1d proved MCP `instructions` surface: `leo mcp-server` returns the SystemContext as `instructions` when serving an antigravity client (passed through env, e.g. the existing launch env).
  - Otherwise `Args` ignores `SystemContext`, documented like opencode.
- **Failing tests first:** exact argv/env for read-only; the system-context test for whichever path Step 1 picked.
- **Verify:** `go test -race ./internal/harness/antigravity/ ./internal/mcp/`

## Step 9: harness-name switches (minimal, additive: the pi branch edits the same lines)

| Site | Change |
|---|---|
| `internal/drain/busy.go:47` | `case "antigravity": tmux.AntigravityComposerClassifier` |
| `internal/consult/notify_deliver.go:51` | add to `notificationClassifier` |
| `internal/consult/interactive_adopt_runtime.go:80` | codex-like branch |
| `interactive_runtime.go:250,260` | codex-like branch |
| `reopen.go:130`, `restart_adopt.go:161`, `target.go:126`, `interactive.go:210`, `consult.go:402` | per behaviour (read each; codex-like unless it is opencode-specific) |
| `internal/procown/procown.go:114` | add `"antigravity"`; match the process name from 1f (`ps`): the wrapper `agy` or the cask's `antigravity` |
| `internal/web/caller.go:80` | add to case |
| `web/schema/options.go:103` | antigravity schema |
| `web/dispatch_mode.go:17` | none unless needed |
| `internal/mcp/harnesscaps.go:18` | `clientInfo.name` from 1d → true only if it honours the same capabilities as claude/opencode |
| `internal/leomcp/migrate.go:76` | antigravity → `AGENTS.md` (also reads `GEMINI.md`; leo writes `AGENTS.md`) |

- `internal/agent/*`, `run/runner.go:199`, `daemon/server.go:767` and `service/process.go:1250` are claude- or opencode-only gates: leave them untouched unless reading the site shows otherwise.
- **Failing tests first:** extend the existing table tests: `notify_deliver_test`, `interactive_runtime_test`, `interactive_adopt*_test`, `reopen_test`, `restart_adopt_test`, `target_test`. Add small table tests where none exist: busy, procown, harnesscaps, migrate, caller, schema.
- **Verify:** `go test -race ./internal/consult/ ./internal/drain/ ./internal/procown/ ./internal/mcp/ ./internal/leomcp/ ./internal/web/...`

## Step 10: leo doctor

- **Files:** `internal/cli/doctor_antigravity.go`, plus a test. Runs only when config uses `antigravity` (`cfg.UsesHarness`).
- **Warns when:**
  - `agy` is missing, or `agy --version` < 1.5.20
  - `xattr -p com.apple.quarantine` is set on the resolved Caskroom binary (darwin only). Print the exact `xattr -dr com.apple.quarantine <path>` fix.
  - `agy models` exits non-zero / says "sign in", only if 1g showed a cheap check
- **Failing tests first:** exec seam stubbed; exact argv asserted for each probe; each warning text.
- **Verify:** `go test -race ./internal/cli/ -run Doctor`

## Step 11: e2e

- **Files:** `e2e/e2e_test.go` (fake `agy` built like the fake codex, :94), `e2e/antigravity_test.go`.
- **Coverage:** oneshot, persistent agent, and interactive dispatch with reopen.
- **Gate:** if 1a passed, run against `fakegemini` plus the real agy in an isolated HOME. Otherwise gate on `LEO_E2E_ANTIGRAVITY=1` and a signed-in agy.
- **Verify:** `env -i HOME=$HOME PATH=$PATH TMUX_TMPDIR=$(mktemp -d) make e2e` (never from a dispatch pane without `env -i`).

## Step 12: docs

- Add an Antigravity section to `docs/configuration/harnesses.md`: support matrix row, install, the quarantine fix, sign-in, the option reference, no approval cards, and the system-context caveat or MCP-instructions note.
- Add the e2e gate to `CONTRIBUTING` or the e2e README if 1a failed.

## Step 13: integration gate

- Check load, then run `heavy make test` (background), `make lint`, and the Step 11 e2e command.
- Review: dispatch `review` on `git diff main...HEAD` (hook translator and plugin install touch the user's agy config).
- Live check (**Evan's sign-in**): one real `leo_dispatch` on an antigravity template covering turn, reopen and result delivery; one persistent agent restart and resume.
- Installing the plugin into the real `~/.gemini` happens here and **needs Evan's OK first**.

## Risks / open questions (not settled by the spec)

1. **The plugin's MCP server loads in Evan's own agy sessions too.** `leo mcp-server` without leo identity env must start cleanly and expose nothing harmful (or no tools). Confirm its current no-identity behavior in Step 5. Without that guard, every personal agy session gets leo tools.
2. **The real `~/.gemini/antigravity-cli` and `~/.gemini/config` were created at 18:50 today, outside the explorer's commands.** Find out what wrote them (the spike or a manual `agy` run) before relying on "clean real HOME".
3. **Where the session ID file lives.** The adapter must not consult leo config, so Step 7 keys the file under agy's config dir by `LEO_PROCESS_NAME`. If the orchestrator prefers it under leo state, it needs a `SessionHandle`/env field. Decide before Step 7.
4. **Process name for procown.** `/opt/homebrew/bin/agy` is a wrapper around the cask's `antigravity`, so ps may show either. Step 1f records which.
5. **Hot reload.** Docs say new plugins hot-load but running MCP servers need a restart. A hash-change reinstall while agy agents are live may leave them on the old MCP or hooks until relaunch. Accept that and document it, or bounce the affected agents.
6. **Single-turn final text from the transcript.** If the transcript format is unstable across agy versions, the Stop result breaks silently. Pin a fixture per supported version and have doctor's version floor cover it.

## Orchestrator decisions on the risks (2026-11-29)

1. **Guard required.** `leo mcp-server` started without leo identity env must start cleanly and expose no tools. Add a failing test for this in Step 5, or wherever the mcp-server entry point lives.
2. The real `~/.gemini` writes at 18:50 came from Evan running agy by hand while fixing the quarantine. No action.
3. Keep the planner's choice: the ID file lives under agy's config dir, keyed by `LEO_PROCESS_NAME` (agents) or `LEO_DISPATCH_ID` (dispatches). No new `SessionHandle` field.
4. Step 1f records the process name.
5. Accept and document it. Agents pick up a reinstalled plugin on their next relaunch, and nothing bounces them automatically.
6. Accept. Keep a transcript fixture for 1.5.20, and keep doctor's minimum version at the fixture's version.

## Step 1 evidence (2026-11-29, agy 1.5.20, isolated HOME + private tmux socket)

**Decision: plugin.** Plugin hooks fire outside a git repo and both hooks and plugin MCP servers inherit agy's env. The overlay fallback (1i) is not needed.

| # | Result |
|---|---|
| 1a | **Pass.** API-key mode reads `~/.gemini/antigravity-cli/settings.json` (not `~/.gemini/settings.json`): `{"modelProvider":"gemini"}` + `GEMINI_API_KEY` + `GOOGLE_GEMINI_BASE_URL`. agy calls `POST /v1beta/models/<model>:streamGenerateContent?alt=sse`. A fake endpoint serves oneshot, tools and the TUI, so **the e2e sign-in gate is dropped**; e2e needs only `agy` on PATH. |
| 1b | **Pass.** `plugin validate --strict` is clean (one "no logo" note). `plugin install <dir>` **copies** the three files into `~/.gemini/config/plugins/leo/`; it writes no `config.json` entry (enabled by default). `agy mcp list` does not show plugin servers; `plugin list --json` does. The plugin MCP server is namespaced `leo_<server>`. |
| 1c | **Pass.** Hooks run via `sh -c` in the plugin dir with agy's env (+`PLUGIN_ROOT`). Fixtures: `internal/harness/antigravity/testdata/hooks/*.json`. Findings that change the design: (1) **SessionStart fires at the first prompt, not at launch, and not on `--conversation` resume.** (2) **PreInvocation fires per model call** (`invocationNum` 0,1,… within one turn); only `invocationNum==0` is a new user prompt. (3) **A PreToolUse reply of `{}` is a DENY** ("tool call denied by pre-tool hook"). The pass-through reply is `{"decision":"ask"}`, verified identical to no hook (reads run, writes need permission, `--dangerously-skip-permissions` auto-approves). (4) Matcher is a regex: `run_command\|write_file` works; `read_file` then never reaches the hook. |
| 1d | Env inherited: **yes**. `clientInfo.name` = **`antigravity-client`** (v1.0.0); agy first sends `server/discover` (protocol 2026-07-28), then `initialize` (2025-11-25). MCP `instructions` **do not** reach the prompt: agy writes them to `~/.gemini/antigravity-cli/mcp/<plugin>_<server>/instructions.md` (global per server name, so per-agent text would race) and lists the server's tools as "Lazy". **SessionStart `injectSteps[].systemMessage` does reach the model** (sentinel seen in the request). |
| 1e | **`--mode plan` does not block writes**: with `--dangerously-skip-permissions`, `write_file`, `edit_file` and `run_command` all ran. PreToolUse `{"decision":"deny","reason":…}` blocked all three. Write tools: `write_file`, `edit_file`; shell: `run_command`. Delegation tools that could write out of band: `invoke_subagent`, `define_subagent`, `manage_subagents`, `swarm`, `run_workflow`. |
| 1f | Fixtures `internal/tmux/testdata/antigravity_*.txt`. Composer `> ` sits between two rules in every state. Idle footer `? for shortcuts`; busy footer `esc to cancel` (spinner `Generating...` / `Running command...`). **Escape mid-turn interrupts** (`⎿ Interrupted · …`) and **fires no Stop hook** (mid-generation and mid-tool), so no `USER_CANCELED` Stop was ever observed. **Ctrl-C at idle does not exit**: it arms `press ctrl+c again to exit` (still armed after 10 s); Escape disarms it. `tmux.AbortPrompt` sends Escape before C-c, so repeated aborts never double-press: **no AbortKeys override needed**. First launch per HOME shows a theme picker, then a ToS/data-use consent screen (default `[x]`), then a per-workspace trust dialog. Trust is stored as `trustedWorkspaces` (resolved path) in `antigravity-cli/settings.json`; **`--settings '{"trustedWorkspaces":["<ws>"]}'` skips the dialog without writing any file.** `--conversation <id>` resumes with history. ps shows the cask binary **`antigravity`** (the `agy` wrapper execs it). |
| 1g | Signed out: `agy models` exits **1** with "Please sign in to view available models"; signed in (API key) exits 0. The TUI shows "You are currently not signed in." / "Select login method:" (`antigravity_signin.txt`). `agy --version` prints `1.5.20`. |
| 1h | Oneshot JSON: `{"conversation_id","status":"SUCCESS"\|"ERROR","response","error","duration_seconds","num_turns","usage":{"input_tokens","output_tokens","thinking_tokens","cache_read_tokens","total_tokens"},"finished_reason"}`; error exit code 3, stderr carries an `AGY_ERROR: {…}` line. Error Stop: `terminationReason:"ERROR"`, `error` set, `fullyIdle:true`. Transcript: `transcriptPath` = `<HOME>/.gemini/antigravity-cli/brain/<cid>/.system_generated/logs/transcript_full.jsonl`, one JSON step per line (`step_index`, `source`, `type`, `status`, `content`); `PLANNER_RESPONSE` steps carry `input_tokens`/`output_tokens`/`cache_read_tokens`. A turn's final text is the `content` of the last `PLANNER_RESPONSE` after the last `USER_INPUT`. |
| 1i | Not needed. |
| 1j | **Blocked on sign-in**; folded into the Step 13 live check. |

**Consequences for later steps**
- System context goes through the **SessionStart hook's `injectSteps`** (the adapter passes it in env; the hook prints it). This replaces the spec's "MCP instructions, else drop" because MCP instructions are not surfaced (1d) and SessionStart injection is verified. It persists in the conversation, so resume keeps it.
- PreToolUse is registered only with matcher `run_command|write_file|edit_file|invoke_subagent|define_subagent|manage_subagents|swarm|run_workflow`, and always answers `{"decision":"ask"}` unless leo read-only is set (then deny). Never `{}`.
- PreInvocation maps to UserPromptSubmit only when `invocationNum == 0`.
- Workspace trust rides in argv (`--settings`), so `PreLaunch` writes nothing into the user's agy config.
- Onboarding (theme, ToS) and sign-in screens are launch failures with "run `agy` once and finish setup/sign-in", never dismissed by leo.
- procown matches `antigravity`.
- (Found in Step 11) First-run onboarding completion is stored in `~/.gemini/antigravity-cli/cache/onboarding.json` (`{"consumerOnboardingComplete":true,"enterpriseOnboardingComplete":false,"onboardingComplete":true}`). The e2e seeds it in its throwaway HOME, together with `antigravity-cli/settings.json` `{"modelProvider":"gemini"}`, so the real agy boots straight to the composer with no screens to answer. With text in the composer, agy replaces the footer with a right-aligned model badge.
