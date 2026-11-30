# pi harness: implementation plan

Spec: `docs/specs/2026-11-29-pi-harness.md` (source of truth). pi 1.7.0, `@earendil-works/pi-coding-agent`.

## Branching

Build on `feat/antigravity-harness` (worktree `d-af018f386f45`), then rebase onto main once agy merges. pi reuses agy's additions instead of adding parallel ones:
- `harness.HeadlessPreparer` / `harness.PrepareHeadless` (`harness.go`, called from `run/runner.go` and the consult headless path)
- `tmuxtui.Config.DiagnoseFn` + `tmux.CapturePane` (`tmux/capture.go`)
- the per-harness composer branch in `composerScopeText` (`tmux/inject_into.go:282`)
- the rule that dispatch turn tracking has no StopFailure, so an errored dispatch turn reports as `Stop` carrying `error` (`antigravity/hookmap.go:88`)
- TMUX/TMUX_PANE stripping from agent shell commands (codex argv, opencode `leo-shellenv.js`, agy PreToolUse rewrite)

## Facts already established (explore, 2026-11-29)

- `--session-id <id>` creates or opens the session in the cwd. `--session <path|id>` and `--fork <path|id>` both exist, but neither combines with the other.
- `--thinking` accepts `off|minimal|low|medium|high|xhigh|max`. `--tools` is an allowlist and "keeps MCP tools unless an entry starts with mcp__".
- `--agent-dir` equals `PI_CODING_AGENT_DIR`. `--offline` equals `PI_OFFLINE=1`.
- There is **no per-launch MCP flag or env var**. MCP sources are `~/.pi/agent/mcp.json` and `.pi/mcp.json`; the project file is trust-gated and lives in the user's repo, so it is rejected.
- MCP client: `McpClient({name:"pi", …})` in `dist/bundle/chunks/chunk-AIIDHDL2.js:80`, so `clientInfo.name` is `pi`.
- Escape is bound to `app.interrupt`. Ctrl+C clears the editor, and a second Ctrl+C exits. Two Escapes within 500 ms on an empty editor run `doubleEscapeAction` (`/tree`, `/fork` or none).
- Session file: `<agent-dir>/sessions/--<cwd-dashed>--/<ts>_<uuid>.jsonl`.
- `-p --mode json`: the first line is `{"type":"session",id,…}`, and the stream ends with `agent_settled`. Errors show as `message.stopReason:"error"` plus `errorMessage`.
- Footer: line 2 is `↑in ↓out … <pct>%/<window>` on the left and `<model.id>[ • <thinking>]` on the right.
- `LaunchSpec.Name` is empty for tasks. Codex `TurnHooks` ignores `reportCmd` and wires `leo hook` itself (`codex/hooks.go:23,78`).
- opencode writes its plugin from `Env` (`opencode/options.go:120`) into `os.UserCacheDir()/leo/opencode/` (content-addressed).

## Step 1: live verification (no repo code; records evidence + fixtures)

Isolated setup, never touching `~/.pi` or the production leo/tmux:
```sh
W=$(mktemp -d); export PI_OFFLINE=1; mkdir -p $W/user $W/ov $W/ws
# fake OpenAI-compatible provider: reuse /tmp/pispike.J2dA/fake if present, else a 40-line node server
cp /tmp/pispike.J2dA/agentdir/models.json $W/user/   # provider "fake", baseUrl → fake server
# probe MCP server: node script logging initialize params + process.env to $W/mcp.log, one tool "probe_echo"
```
- **1a. MCP via agent dir.** Write `$W/user/mcp.json` = `{"mcpServers":{"probe":{"command":"node","args":["$W/probe.mjs"],"env":{"PROBE_TOKEN":"${PROBE_TOKEN}"}}}}`. Run `PROBE_TOKEN=abc LEO_PARENT=1 pi --agent-dir $W/user -p --mode json --model fake/echo "call probe_echo"`. Pass when `$W/mcp.log` shows initialize and the tool call. Also record:
  - whether `${PROBE_TOKEN}` interpolates (abc)
  - whether the parent-only `LEO_PARENT` reaches the server (pi's identity-passing mechanism)
- **1b. Overlay.** Populate `$W/ov` with symlinks to every entry of `$W/user` except `mcp.json`. Write a merged `$W/ov/mcp.json` (probe plus a second `leo` probe). Run with `--agent-dir $W/ov`. Pass when:
  - both servers connect
  - `$W/user/mcp.json` is byte-identical afterwards
  - the sessions land in `$W/user/sessions` through the symlink
  - writes to `settings.json` follow the link

  Repeat with `$W/user/sessions` absent and record where pi creates it.
- **1c. clientInfo.name.** Read it from `$W/mcp.log` (expect `pi`).
- **1d. Session pinning.** Run `U=$(uuidgen | tr A-Z a-z)`, then `pi --agent-dir $W/ov --session-id $U -p "remember 7"`. Then:
  - `ls $W/user/sessions/*/*$U*` (does the file carry `$U`?)
  - `pi --agent-dir $W/ov --session $U -p "what number"` (the fake server echoes the message count)
  - also `--fork $U --session-id <new>`
- **1e. Escape abort + readiness (tmux).** `tmux -L pispike new -d -s p -x 200 -y 50 "cd $W/ws && pi --agent-dir $W/ov --model fake/slow -e /tmp/pispike.J2dA/ext/spike.ts"`. Then:
  - Capture idle, typed, busy and aborted screens into `internal/tmux/testdata/pi_{idle,typed,busy,aborted}.txt`.
  - `send-keys -t p Escape` mid-stream. Confirm the abort and the `agent_settled{aborted:true}` line.
  - Replay `tmux.AbortPrompt` twice back to back at idle (Escape, C-c, Escape, C-c). Does pi exit?
  - Escape twice within 500 ms on an empty editor with the default settings. Does `/tree` open?
  - Record `#{pane_current_command}` and `ps -o comm= -p <pane_pid>` (pi is a node script, so expect `node`).
  - Never `2>` redirect in the pane.
  - `tmux -L pispike kill-server` only, never a bare `tmux kill-server`.
- **1f. Event fixtures.** With spike.ts logging every event to JSONL, record into `internal/harness/pi/testdata/events/`:
  - `turn.jsonl`, a normal turn
  - `error.jsonl`, fake returns 500: event order of `turn_end{outcome:error}`, `auto_retry_*` and `agent_settled`
  - `abort.jsonl`
  - `quit.jsonl`, `/quit` → `session_shutdown{reason}`
  - `queued.jsonl`, a prompt sent mid-turn
- **1g. TMUX stripping.** In `types.d.ts`, check whether `tool_call` (or a bash spawn hook) can rewrite a bash command or env. Prove it with an extension that prefixes `unset TMUX TMUX_PANE;` and a fake tool call to `echo "[$TMUX]"`, run inside the pispike tmux.
- **1h. Oneshot.** Record the exit code and stdout for a 500 from the fake server (`echo $?`). Save `testdata/oneshot_{ok,error}.jsonl`.
- **1i. Read-only.** Run `--tools read,grep,find,ls` with the overlay MCP. The tool list should have no bash/edit/write and should keep the MCP tools.
- **1j. Not-signed-in screen.** Start pi with an agent dir that has no `auth.json` and a model from a real provider. Capture `pi_signin.txt` for `DiagnoseFn`.
- **1k. Code reads** (explore dispatch is fine):
  - every caller of `Harness.Env(` and whether all four launch paths call it (task, agent, headless dispatch, interactive dispatch)
  - how a codex dispatch's `leo hook` reaches `/api/agent/hook` (payload, `LEO_DISPATCH_ID`), so the extension mirrors it with a direct POST
  - what `mcp/harnesscaps.go:18` gates
- **Output:** append a "Step 1 evidence" table to this plan, with fixtures, and commit them (`docs:` + `test:` fixtures only).
- **Decision rule for MCP:** if 1a fails for the agent dir, stop and raise it (no fallback exists). If 1a passes, use the overlay (1b). Identity rides `${VAR}` interpolation if 1a shows it works, otherwise literal values are written per launch (see risk 2).

## Step 2: package skeleton, registry, options, model, effort
- **Files:**
  - `internal/harness/pi/{pi.go,options.go,main_test.go,pi_test.go,options_test.go}`
  - `internal/config/harness.go` (blank import)
  - `internal/web/schema/options.go:103` (model placeholder `provider/id`)
  - `internal/web/testdata/configapi/schema.json` (golden)
- **What it adds:**
  - `Name()="pi"`, `Binary()="pi"`, `SupportsChannels()=false`, `SupportsKind` = all kinds
  - `ValidateModel` → `harness.ValidateModelFormat`
  - `ValidateEffort` (`EffortValidator`) with the 7 levels
  - `Options struct{ LeoMCPBridge … }`, unexported/not in schema. `DecodeOptions` is strict, so unknown keys are an error. `OptionsSchema()` is empty.
- **Failing tests first:**
  - `TestRegistered`
  - `TestValidateEffort` (each level ok, `ultra` rejected)
  - `TestDecodeOptionsRejectsUnknownKey`
  - `schematest.Run(t, pi.New(), nil, nil)`
  - the config-API golden diff
- **Verify:** `go test -race ./internal/harness/pi/ ./internal/config/ ./internal/web/...`

## Step 3: argv (Args, SessionArgs, InteractiveResumer, SessionArgsRefresher)
- **Files:** `pi.go`, `session.go`, `pi_test.go`.
- **Interactive argv:** `pi [--model M] [--thinking E] [--append-system-prompt CTX] [--tools read,grep,find,ls] -e <ext> --agent-dir <ov> (--session-id U | --session U)`
- **Oneshot argv:** `pi -p --mode json …same… <prompt>`
- A fresh session gets a leo-minted UUID via `SessionIDStore`. Resume rewrites it to `--session U`.
- **Failing tests first:**
  - an exact-argv table for each kind × model × effort × system context × read-only × fresh/resume
  - `TestArgsNeverRedirectStderr`: no `2>` in argv or in the shell command
  - `TestArgsExcludeTmuxFromShellEnvironmentForEveryLaunchKind`, modelled on codex `codex_test.go:271`
  - refresh swaps `--session-id` ↔ `--session`
- **Verify:** `go test -race ./internal/harness/pi/ -run 'Args|Session'`

## Step 4: overlay + extension install
- **Files:**
  - `internal/harness/pi/{overlay.go,overlay_test.go,ext.go}`, `extension/leo-turns.ts` (embed)
  - `internal/leomcp/env.go` (`PiBridge`, beside `OpenCodeBridge` :136)
  - `internal/consult/child_mcp.go:20`
  - `internal/agent/args.go:~86` and `internal/run/runner.go` (Options type-switch cases that inject the bridge)
- **Overlay:** `ensureOverlay` builds `<root>/<Name or _tasks>/`:
  - every entry of `~/.pi/agent` symlinked, except `mcp.json`
  - a generated `mcp.json` = the user's servers + `leo` (leo wins a name clash)
  - written via temp file + rename, idempotent
- **Extension:** written content-addressed like opencode (`attention.go:36`).
- **Where it's called:** from `Env(spec)` (opencode precedent). Any launch path that 1k shows skips `Env` calls the same function through agy's `HeadlessPreparer`/`InteractivePreparer`. No new interface.
- **Failing tests first** (temp HOME):
  - the merge result
  - the symlink set
  - `~/.pi/agent/mcp.json` byte- and mtime-unchanged
  - a second run is a no-op
  - a missing user `mcp.json`
  - malformed user `mcp.json` → launch error naming the file
  - the extension file content-hash path
- **Verify:** `go test -race ./internal/harness/pi/ ./internal/leomcp/ ./internal/agent/ ./internal/run/ ./internal/consult/ -run 'Pi|Overlay|Bridge'`

## Step 5: `leo-turns.ts` (TurnHooker)
- **Files:**
  - `extension/leo-turns.ts`
  - `internal/harness/pi/{hooks.go,hooks_test.go}`
  - `testdata/ext_harness.mjs`, which replays `events/*.jsonl` against a stub `pi` API and captures `fetch`, like `opencode/testdata/turn_plugin_harness.mjs`
- **`TurnHooks`** returns `-e <ext>`. Write the extension as type-annotation-free TS so node can import it in the harness.
- **Mapping, per spec:**
  - `input` → `UserPromptSubmit` (+prompt)
  - `agent_settled{aborted:false}` → `Stop` (+`last_assistant_message`)
  - `aborted:true` → `Interrupt`
  - `turn_end{outcome:error}` followed by settle → `StopFailure` for agents, but **`Stop` with `error` for dispatches** (agy lesson)
  - `session_shutdown{reason:"quit"}` → `SessionEnd`
  - `session_start` reports `getSessionId()`
- **Auth and payload:** identical to `leo-turns.js` (`token`, `payload`, Bearer `LEO_API_TOKEN`). Plus the bash TMUX strip found in 1g. The turn-reporting part stays inert without the identity env.
- **Failing tests first:** one Go test per fixture asserting the exact POST sequence. Also a mid-turn queued prompt yields no early Stop, and an error followed by a retry that succeeds yields a plain Stop.
- **Verify:** `go test -race ./internal/harness/pi/ -run Hook`

## Step 6: ParseEvents + UsageAccounter
- **Files:** `internal/harness/pi/{parse.go,usage.go}` + tests on `testdata/oneshot_*.jsonl`.
- **`ParseEvents`:**
  - result text = the last assistant `message_end` before the final `agent_settled`
  - `stopReason:error` → an error result
  - session id from line 1
- **Usage:** use the JSONL path the spec allows. `UsageAccumulator.AddLine` sums the assistant `message.usage` fields (input, output, cacheRead, cacheWrite, reasoning, cost.total) from both the oneshot stdout and the session file lines, because the interface consumes JSONL lines and extension forwarding would need a new hook payload field.
- **Failing tests first:** parse ok/error fixtures; usage totals across a 2-turn fixture; duplicate `message_update` lines are not double-counted.
- **Verify:** `go test -race ./internal/harness/pi/ -run 'Parse|Usage'`

## Step 7: driver
- **Files:**
  - `internal/harness/pi/driver.go`
  - `internal/tmux/{composer_pi.go,composer_pi_test.go}`
  - the `composerScopeText` branch in `internal/tmux/inject_into.go`
  - the `tmuxtui.Config.AbortKeys` field, only if 1e shows the double C-c exits pi
- **`tmuxtui.New`** with:
  - `Probe`: the idle-footer marker plus `PiComposerClassifier`
  - `RefreshArgsFn` (Step 3)
  - `RecoverFn`: on a quick exit while resuming, clear and relaunch fresh, as codex does
  - `DiagnoseFn`: the 1j screen → "pi is not logged in: run `pi` and /login"
  - `DiscoverIDFn` = nil, because the ID is pinned
- **`AbortTurn`:** Escape (the default `AbortPrompt` if 1e is safe; otherwise `AbortKeys: Escape`).
- **Failing tests first:**
  - classifier on idle/typed/busy/aborted fixtures
  - scope text for the typed fixture
  - diagnose on the sign-in fixture
  - the abort's exact tmux argv, with the tmux seam stubbed (macOS CI has no tmux; test with `env -u TMUX`)
- **Verify:** `go test -race ./internal/harness/pi/ ./internal/tmux/ ./internal/harness/tmuxtui/`

## Step 8: ReadOnlySandboxer
- `SupportsReadOnlySandbox()=true`. `spec.ReadOnly` adds `--tools read,grep,find,ls` (already in Step 3's table). `consult/target.go:66` picks it up through the interface.
- **Test:** the target check accepts pi for read-only roles.
- **Verify:** `go test -race ./internal/harness/pi/ ./internal/consult/ -run ReadOnly`

## Step 9: harness-name switches (additive; same lines as agy)

| Site | Change |
|---|---|
| `drain/busy.go:48` | `case "pi": tmux.PiComposerClassifier` |
| `consult/notify_deliver.go:53` | add to the classifier table |
| `consult/interactive_adopt_runtime.go:80` | pi case (agy already turned it into a switch) |
| `procown/procown.go:114` | the process name from 1e. If it's `node`, match `node` only when argv[1] ends in `/pi`, never bare `node` |
| `web/caller.go:80` | same name rule |
| `mcp/harnesscaps.go:18` | `"pi"`: true only if 1k shows pi honours what the entry gates |
| `leomcp/migrate.go:76` | `pi` → `AGENTS.md` |
| `consult/{interactive.go:210,consult.go:402,reopen.go:130,restart_adopt.go:161,target.go:126}`, `web/dispatch_mode.go:17` | none if the `TurnHooker`/`InteractiveResumer` checks already admit pi. Read each; add a case only where it's opencode-specific |

- Leave alone (claude- or opencode-only gates): `agent/{switch,manager,environments}.go`, `run/runner.go:199`, `daemon/server.go:767`, `service/process.go:1250`. pi has `--append-system-prompt`, so it needs no global `AGENTS.md` refresh.
- **Failing tests first:** extend `busy_test`, `notify_deliver_test`, `restart_adopt_runtime_test`, `procown_test`, harnesscaps, migrate and `handlers_consult_test`.
- **Verify:** `go test -race ./internal/consult/ ./internal/drain/ ./internal/procown/ ./internal/mcp/ ./internal/leomcp/ ./internal/web/...`

## Step 10: Forker / SessionMover
- **`Forker`:** `ForkArgs` → `--fork <src> --session-id <new>`, verified in 1d.
- **`SessionMover` + `TranscriptLocator`:** implement only if 1d shows the cwd-dashed directory name is a pure function of the path. `FinishReceive` re-homes the file under the receiving cwd's directory. Otherwise leave it out: `agentmove/preflight.go:77` already refuses with a clear error.
- **Tests:** exact fork argv; a move round-trip in a temp dir.
- **Verify:** `go test -race ./internal/harness/pi/ ./internal/agentmove/`

## Step 11: leo doctor
- **Files:** `internal/cli/doctor_pi.go` + test. Gated on `cfg.UsesHarness("pi")`.
- Warn when `pi` is not on PATH, or when `pi --version` < 1.7.0. Mention the first-start `fd` download.
- **Tests:** the exec seam stubbed with the exact argv `["pi","--version"]`; each warning text.
- **Verify:** `go test -race ./internal/cli/ -run Doctor`

## Step 12: e2e
- **Files:** `e2e/fakeopenai/main.go` (Go fake: echo, slow stream, 500), `e2e/pi_test.go`, `e2e/e2e_test.go` (build the fake).
- **Setup:** a throwaway HOME with `~/.pi/agent/{models.json,auth.json}` pointing at the fake, and `PI_OFFLINE=1` in the test daemon env.
- **Coverage:** oneshot task, persistent agent (restart → resume), interactive dispatch + `leo_send_dispatch` reopen.
- Skip when `pi` is missing or older than 1.7.0.
- **Verify:** `env -i HOME=$HOME PATH=$PATH TMUX_TMPDIR=$(mktemp -d) make e2e`. Never from a dispatch pane without `env -i`. Never against the production daemon.

## Step 13: docs
`docs/configuration/harnesses.md`:
- a pi row in the Support matrix
- a "Pi" section covering install, that auth is the user's job, the `provider/id` model format, the effort levels, no approval prompts, the first-start `fd` download, the overlay agent dir, and that `~/.pi/agent/mcp.json` is never edited

## Step 14: integration gate
- Check the load average. Then run `heavy make test` (background), `make lint`, and the Step 12 e2e.
- Dispatch `review` on `git diff <agy-base>...HEAD`. Use `review.security` for the overlay and extension: symlinks, and token handling in `mcp.json`.
- Live check on Evan's logged-in pi: one real `leo_dispatch` (turn, reopen, result) and one persistent-agent restart/resume. Never restart the production leo service.

## Files both branches touch (expect conflicts; rebase pi after agy merges)
- `internal/config/harness.go`
- `internal/tmux/inject_into.go` (`composerScopeText`)
- `internal/harness/tmuxtui/tmuxtui.go` (if `AbortKeys`)
- `internal/drain/busy.go`
- `internal/consult/{notify_deliver,interactive_adopt_runtime,consult}.go`
- `internal/procown/procown.go`
- `internal/web/{caller.go,schema/options.go,testdata/configapi/schema.json}`
- `internal/mcp/harnesscaps.go`
- `internal/leomcp/{migrate,env}.go`
- `internal/agent/args.go`, `internal/run/runner.go` (the Options switch)
- `internal/cli/doctor.go`, `e2e/e2e_test.go`, `docs/configuration/harnesses.md`

## Risks / open questions (not settled by the spec)
1. **Overlay root.** The spec says `<state>/pi/<agent>/`, but adapters don't read leo config and tasks have no `Name`. Proposal: `os.UserCacheDir()/leo/pi/<Name|_tasks>` (opencode precedent), with a test seam. Or should leo state be plumbed in?
2. **Token at rest.** If 1a shows no `${VAR}` interpolation and no env inheritance, the overlay `mcp.json` must hold literal `LEO_API_TOKEN`/attention-token values on disk. Accept that with 0600 per-agent files, or block?
3. **Read-only roles keep the user's MCP tools**, because `--tools` keeps MCP. Should read-only overlays carry a leo-only `mcp.json`?
4. **Sessions location.** If `~/.pi/agent/sessions` doesn't exist, pi creates sessions inside the overlay, invisible to the user's `pi --resume`. Proposal: `mkdir ~/.pi/agent/sessions` (create only, never edit).
5. **Escape on an idle, empty editor.** A user `doubleEscapeAction` (`/tree`, `/fork`) can fire on repeated aborts. Proposal: abort only when the classifier reads busy.
6. **Process name.** If it is `node`, procown and `caller.go` need argv matching, not `comm`.
7. **CI.** e2e needs pi installed (`npm i -g @earendil-works/pi-coding-agent@1.7.0`) in the e2e job, or it skips there. The spec doesn't say which.
8. **EventRenderer** (dispatch output rendering) isn't in the spec, though codex and opencode have one. Leave pi without it unless dispatch output needs it.

## Orchestrator decisions on the risks (2026-11-29)

1. **Overlay root.** Use `os.UserCacheDir()/leo/pi/<identity>/` behind a test seam. `<identity>` is one directory per launch identity:
   - agent `Name`
   - `task-<task name>` for tasks
   - `dispatch-<id>` for dispatches

   Never use a shared `_tasks` directory: two launches would race on `mcp.json`.
2. **Token at rest.** If `${VAR}` interpolation and env inheritance both fail in 1a, write the literal tokens, with files at 0600 and directories at 0700. Accepted.
3. **Read-only.** Overlays for read-only launches carry a leo-only `mcp.json` (no user servers). Add a test for it.
4. **Sessions dir.** `mkdir -p ~/.pi/agent/sessions` is allowed: create only, never edit.
5. **Abort.** Send Escape only when the classifier reads busy.
6. **Process name.** Match `node` only when argv names the pi entry point, never bare `node`.
7. **CI.** If `.github/workflows` runs e2e, install `@earendil-works/pi-coding-agent@1.7.0` there, pinned. Otherwise skip when pi is missing.
8. **EventRenderer.** pi gets none.

**Branch.** Stacked on `feat/antigravity-harness`. Rebase onto main after agy merges, recreating the base ref first if needed: deleting a stacked base branch closes the child PR.

## Step 1 evidence (2026-11-29, pi 1.7.0, isolated agent dirs + `tmux -L pispike`, fake OpenAI-compatible provider, `PI_OFFLINE=1`)

**Decision: overlay agent dir; identity rides env inheritance.** No literal tokens are written and no `${VAR}` interpolation is used.

| # | Result |
|---|---|
| 1a | **Pass.** `--agent-dir <dir>` loads `<dir>/mcp.json`; the stdio server started, initialized and served a tool call. `${PROBE_TOKEN}` interpolates, but **an unset `${VAR}` fails that server** ("Failed to resolve MCP server … env … from environment variable"), so leo's entry must not interpolate. **Stdio servers inherit pi's whole process env** (a parent-only `LEO_PARENT` and every `LEO_*` reached the server), so leo's entry carries no `env` at all: `LEO_PROCESS_NAME`/`LEO_WEB_PORT`/`LEO_API_TOKEN`/`LEO_DISPATCH_ID` come from the launch env every path already exports. Default MCP exposure is `codemode` (tools not declared to the model); leo's entry sets `"exposure":"direct"`, which the request's tool list confirmed (`mcp__probe__probe_echo`). Tools are named `mcp__<server>__<tool>`. |
| 1b | **Pass.** Overlay = symlinks to every user entry except `mcp.json` + a generated `mcp.json`: both servers connected, the user `mcp.json` stayed byte-identical, sessions landed in the user's `sessions/` through the link. pi writes `settings.json`/`auth.json` with `writeFileSync` (follows symlinks); `auth.json`'s lock uses `proper-lockfile` with realpath (shared with the user's own pi), `settings.json`'s lock uses `realpath:false` (lock file sits in the overlay; accepted). With no user `sessions/`, pi creates `sessions/` **inside the overlay** (decision 4: leo creates `~/.pi/agent/sessions` if absent). |
| 1c | `clientInfo` = `{"name":"pi","version":"1.7.0"}`, protocol `2025-11-25`. |
| 1d | `--session-id U` creates **or opens** U (stderr warns "No project session found … creating a new session with that id" when new); file `<agent-dir>/sessions/--<cwd>--/<ts>_<U>.jsonl`. `--session U` resumes (message count carried), and **exits 1 "No session found matching"** when U is missing. `--fork U --session-id N` creates N with U's history. Unpinned sessions get UUIDv7 ids. Session dir name = `--` + realpath(cwd) without its leading `/`, with `/ \ :` → `-`, + `--` (`session-manager.js:296`): a pure function of the resolved path. |
| 1e | Fixtures `internal/tmux/testdata/pi_{idle,typed,busy,aborted,tree,queued,signin}.txt`. Composer sits between two full-width `─` rules; the line under them is the cwd, then the footer `<pct>%/<window> (auto)` … `<model>[ • <thinking>]`. **Busy = the top rule carries `⠋ Working`** (braille spinner + "Working"); idle top rule is plain. Steering prompts show `Steering: <text>` above the rule. **Escape mid-stream aborts** (`Operation aborted`, `turn_end{outcome:aborted}`, `agent_settled{aborted:true}`, **no `agent_before_settle`**). `tmux.AbortPrompt` twice at idle (Esc, C-c, Esc, C-c) did not exit (Esc disarms C-c), but **two C-c in a row exit pi**, and **two Escapes on an empty editor open `/tree`** (default `doubleEscapeAction`). Hence decision 5: AbortTurn sends only Escape, only when the pane reads busy. Process: `#{pane_current_command}` = `node`; `ps -o ucomm` = `node`; `ps -o comm`/args = `pi` (pi sets `process.title`). |
| 1f | Fixtures `internal/harness/pi/testdata/events/{turn,error,retry_ok,abort,quit,queued}.jsonl`. Normal turn: `input` → `agent_start` → (`turn_start`…`turn_end{outcome:completed}`)×n → `agent_end` → `agent_before_settle{outcome:completed}` → `agent_settled{aborted:false}`. **Error: pi auto-retries 3× (2/4/8 s)**, each attempt its own `agent_start`/`turn_end{outcome:error}`/`agent_end`, then `agent_before_settle{outcome:error}` + one `agent_settled{aborted:false}`. Error then successful retry: last `turn_end` is `completed`. A prompt typed mid-turn arrives as `input{streamingBehavior:"steer"}`, joins the running agent (`turn_start{1}`) and yields **one** `agent_settled`. `/quit` and a double C-c both give `session_shutdown{reason:"quit"}`. `input.source` is `interactive` for typed and `-p` prompts. |
| 1g | **Pass.** A `tool_call` handler that mutates `event.input.command` for `toolName:"bash"` (prefix `unset TMUX TMUX_PANE; `) strips them: `echo [$TMUX]` printed `[T= P=]` instead of the inherited values. |
| 1h | `-p --mode json`: line 1 `{"type":"session","id",…}`, ends `{"type":"agent_settled","aborted":false}`. **An errored run exits 0** (after retries; `auto_retry_start`/`auto_retry_end{success:false,finalError}` lines, assistant `message_end` with `stopReason:"error"`, `errorMessage`). A missing provider key exits **1** with "No API key found for <provider>." on stderr. Usage per assistant message: `usage{input,output,cacheRead,cacheWrite,reasoning,totalTokens,cost{…,total}}`. Fixtures `testdata/oneshot_{ok,error}.jsonl` (system prompt elided). **`-p` prepends piped stdin to the prompt**, so it blocks on an open stdin pipe; Go's nil `cmd.Stdin` (`/dev/null`) is safe. |
| 1i | **`--tools read,grep,find,ls` drops MCP tools from the declared set** (the request carried only the four), and `bash` became "Tool bash not found". `--tools 'read,grep,find,ls,mcp__leo__*'` declares exactly the four plus leo's tools. Read-only argv uses the latter. |
| 1j | Signed out, the TUI starts normally (no sign-in screen); the first prompt prints `Error: No API key found for <provider>.` + `Use /login …` (`pi_signin.txt`) and fires `input` but **no `agent_start`/`agent_settled`**. DiagnoseFn keys on "No API key found for". |
| 1k | All four launch paths call `h.Env(spec)` after `h.Args(spec)` (`agent/args.go:151`, `run/runner.go:1171`, `consult/consult.go:630` + `continuation.go:126`, `consult/interactive_runtime.go:240`), so Env writes the overlay and extension. Codex dispatch hooks run `leo dispatch report`, which POSTs `{event_id, payload}` to `/api/dispatch/<id>/report` (Bearer `LEO_API_TOKEN`, port from `LEO_CONFIG`); a dispatch pane exports `LEO_DISPATCH_ID`, `LEO_CONFIG`, `LEO_WEB_PORT` (web enabled) and `LEO_API_TOKEN` (from the token file) before exec, so the extension POSTs there directly. `/api/agent/hook` is the attention route (`LEO_ATTENTION_TOKEN`), set only for drivers with an `AttentionHooker`; per spec pi has none, so the extension reports dispatch turns only. `mcp/harnesscaps.go` gates — see Step 9. |

**Consequences for later steps**
- **Session ids are discovered, not leo-minted** (agy model). tmuxtui's `Start` delivers the opening prompt only while the id store is empty, and `RefreshSessionArgs` cannot store an id, so a pre-launch pin would swallow the opening prompt. pi picks the id; the extension writes `getSessionId()` at `session_start` to `$LEO_PI_SESSION_FILE` (set by `Env` inside the overlay) and `DiscoverIDFn` reads it. Dispatch payloads carry `session_id`. Resume/refresh uses **`--session-id <id>`** (create-or-open) rather than `--session` (fails when the file was never written, e.g. no prompt before a restart). Explicit `SessionPinned` also renders `--session-id`.
- Extension mapping: `input` with no `streamingBehavior` → `UserPromptSubmit` (steering input is part of the running turn, not a new one); `agent_settled{aborted:true}` → `Interrupt`; `agent_settled{aborted:false}` → `Stop` with the last assistant text, plus `error` (the last assistant `errorMessage`) when the last `turn_end` outcome was `error` (dispatch tracking has no StopFailure); `session_shutdown{reason:"quit"}` → `SessionEnd`; `session_start` → `SessionStart` + session-id file.
- Every interactive launch loads the extension (`-e`, for the TMUX strip); reporting stays inert without `LEO_DISPATCH_ID`. `TurnHooks` therefore adds no args. Tasks (`-p`) skip it.
- Overlay identity directories are prefixed by kind: `agent-<name>`, `task-<name>`, `dispatch-<id>` (so an agent called `task-x` never shares task x's overlay).
- Model ids are `provider/id` (opencode shape) — pi resolves bare ids too, but leo validates only the shared format check, per spec.
