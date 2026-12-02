# Plan: persistent tasks target their owner agent

Spec: `docs/specs/2026-12-01-persistent-task-owner-target.md`. The spec is the source of truth and wins if this plan conflicts with it.

## Shape of the change

**Current persistent path:**
1. `config.ResolveTaskTarget` (`internal/config/target.go:13`) resolves the target.
2. `run.resolveDeliveryTarget` (`internal/run/persistent.go:34`) builds a `daemon.EnsureSpec`.
3. `daemon.EnqueueTask` queues the firing.
4. The session-router pump calls `managerEnsurer.Ensure` (`internal/daemon/ensure.go:76`) before injecting.

`Ensure` spawns from `spec.Template` when no record exists (`ensure.go:96`). It refuses an operator-stopped agent (`ensure.go:93`). Cron reaches the same code because it shells out to `leo run` (`internal/cron/cron.go:226`).

**This change** adds a third target kind and a "must exist, never spawn" Ensure mode. No new daemon endpoint is needed. `EnsureSpec` crosses the socket as JSON (`server.go:955`, no field tags), so new fields need no plumbing.

## Steps

Each step starts from its named failing tests: watch them fail (RED), then make them pass (GREEN). Commit after each step.

### 1. Resolve the owner target in config

**Files:** `internal/config/target.go`, plus every caller of `ResolveTaskTarget`:
- `internal/run/persistent.go:39`
- `internal/agent/switch.go:323` and `:340`
- `internal/chat/owner.go:42`
- `internal/config/config.go:947`

**New return type.** Replace the 4-tuple return with a struct:
- `type TaskTarget struct { Agent string; Template TemplateConfig; Kind TargetKind }`
- `TargetKind` is one of `TargetTemplate`, `TargetImplicit`, `TargetOwner`.
- `ResolveTaskTarget(taskName) (TaskTarget, error)`.
- Callers that read `implicit` now check `Kind == TargetImplicit`.

**Rules:**
- **Template unset, owner set:** return `{Agent: owner, Kind: TargetOwner}` with a zero `Template`. Do not synthesize from the task's fields.
- **Template set, owner unset or equal to the template key:** unchanged (`TargetTemplate`). A template's agent name is its map key; there is no alias field.
- **Template set, owner set and different:** error `task %q: owner %q does not match template %q (a persistent task runs in its template's agent)`.

**Failing tests** (`internal/config/target_test.go`):
- `TestResolveTaskTargetOwner`
- `TestResolveTaskTargetOwnerEqualsTemplate`
- `TestResolveTaskTargetOwnerTemplateMismatchErrors`
- `TestResolveTaskTargetOneshotWithOwnerStillErrors`
- Update the 5 existing target tests to the struct return.

**Verify:**
- `go test -race -run 'TestResolveTaskTarget' ./internal/config/`
- `go build ./... && go vet ./...`

### 2. Validation for owner targets

**File:** `internal/config/config.go:947-959`.
- The mismatch error surfaces through the existing `ResolveTaskTarget` call.
- Skip the `channels`/`dev_channels` subset checks when `Kind == TargetOwner`. Add a comment that the agent's channels are runtime state.

**Remote owners** are already rejected for every task by `IsAgentName` (`internal/config/chat.go:104`; its regex rejects `@`). Pin this with a test for persistent tasks; no code change.

**Failing tests** (`target_test.go`):
- `TestValidatePersistentOwnerTemplateMismatch`: the error names the task, the owner and the template.
- `TestValidatePersistentOwnerSkipsChannelSubset`: channels that appear in no template → no error.
- `TestValidatePersistentRemoteOwnerRejected`: `owner: bot@host` → error.

**Verify:** `go test -race -run 'TestValidate(Task|Persistent)' ./internal/config/`

### 3. Warnings for ignored fields

**New method:** `(*Config).TaskOwnerTargetWarnings() []string` in `internal/config/target.go`.
- Warns when an owner-targeted persistent task sets `workspace`, `model` or `channels` (plus any fields added under D4 below).
- Message: `tasks.X.<field> is ignored for targeting: owner agent Y uses its own`.
- Output is sorted.

**Wiring:** add it to `configWarningFindings` (`internal/cli/validate.go:199-212`) next to `DelegationWarnings`. `doctor` shares this path.

**Failing tests:**
- `TestTaskOwnerTargetWarnings` (config): a table with one case per field, plus no warnings for template, implicit and oneshot tasks.
- An `internal/cli` validate test asserting a `SeverityWarn` finding. Mirror the existing warnings test there.

**Verify:**
- `go test -race -run 'TestTaskOwnerTargetWarnings' ./internal/config/`
- `env -u TMUX go test -race -run 'Validate' ./internal/cli/`

### 4. Ensure: must-exist mode (daemon)

**File:** `internal/daemon/ensure.go`. Add two fields to `EnsureSpec`:
- `MustExist bool`: set for owner targets; never spawn.
- `Task string`: used only in diagnostics.

**`Ensure` behavior when `MustExist` is set:**
1. Live → return nil.
2. `MovedErr` → refuse, as today.
3. `Stopped(name)`, for any `WakeOnMessage` value → `Start(name)`. The spec says to resume suspended or stopped agents. This deliberately differs from template targets, which refuse operator-stopped agents.
4. Otherwise → `fmt.Errorf("persistent task %q: owner agent %q does not exist", spec.Task, spec.Name)`. Never call `SpawnFromTemplate`.

Leave the non-`MustExist` branches byte-identical.

**Failing tests** (`internal/daemon/ensure_test.go`, using `fakeEnsureMgr`):
- `TestEnsureMustExistLiveIsNoop`
- `TestEnsureMustExistWakeableStarts`
- `TestEnsureMustExistOperatorStoppedStarts`
- `TestEnsureMustExistMissingFailsWithoutSpawn`: asserts spawn is never called and checks the error text.
- `TestEnsureMustExistMovedRefuses`
- `TestEnsureMustExistStartFailurePropagates`

**Exactness check (read-only):** `Live`, `Stopped` and `Wakeable` must resolve by exact or normalized name (`resolveStored`/`exactNameCandidates`, `internal/agent/manager.go:2389,2425`).
- `Start` uses fuzzy `Resolve` (`internal/agent/resolve.go:54`). It is only reached after an exact `Stopped` hit, so the exact tier wins.
- If no existing test covers that ordering, add `TestStartPrefersExactNameOverSuffixMatch`.

**Verify:** `go test -race -run 'TestEnsure' ./internal/daemon/`

### 5. Runner: owner delivery target

**File:** `internal/run/persistent.go`. For `TargetOwner`, `resolveDeliveryTarget` sets:
- `queueKey` and `tmux` from the owner
- `ensure.MustExist = true`
- `ensure.Task = taskName`

The existing post-success `agentstore.Update(..., queueKey)` then writes the session ID to the owner's record, as it does for template targets.

**Failing tests** (`internal/run/persistent_test.go`, with the existing `EnqueueTask`/`AwaitTask` stubs):
- `TestResolveDeliveryTargetOwnerTaskMustExist`
- `TestRunPersistentOwnerTaskEnqueuesIntoOwnerQueue`: checks the queue key, `tmux` equal to `agent.SessionName(owner)`, and `MustExist`.
- `TestRunPersistentOwnerMissingRecordsFailure`: the await returns an `ensure: …owner agent…` error; the history row is a failure whose reason names the task and the owner.

Decisions D1 and D2 below land in this step, each with its own test once settled.

**Verify:** `go test -race -run 'TestResolveDeliveryTarget|TestRunPersistent|TestPersistentFailure' ./internal/run/`

### 6. Template switch and `templateOf` (agent)

- `persistentTaskFor` (`internal/agent/switch.go:318`) now also matches owner-targeted tasks, so switching an owner agent's template is refused (see D3).
- `templateOf` keeps using `cfg.Templates[rec.Template]` for owner targets. Only `TargetImplicit` synthesizes a template.

**Failing test:** `TestSwitchRefusedForOwnerTargetedAgent`, or its inverse depending on D3.

**Verify:** `go test -race -run 'Switch|TemplateOf' ./internal/agent/`

### 7. Chat thread

`chat.ResolveOwner` (`internal/chat/owner.go:40`) already prefers `tc.Owner`. Only the step-1 signature update is needed. No new test: it is a pass-through.

**Verify:** `go test -race ./internal/chat/`

### 8. Web schema help

**Owner help text** (`internal/web/schema/registry.go:154`) becomes:
"Agent whose Leo Chat thread gets this task's cards. On a persistent task with no template, the existing agent the task runs in (resumed if stopped, never spawned); empty picks the persistent target, the workspace's agent, or assistant."

**Template help text:** adjust it if it implies the implicit agent is the only alternative.

**Golden:** regenerate with `go test ./internal/web -run TestConfigAPIGolden -update`, then review the diff of `testdata/configapi/schema.json`. The golden is the check; no new test.

### 9. Docs and changelog

- **`docs/configuration/persistent-tasks.md`:**
  - Add a section "## Owner target — run inside an existing agent" after the explicit-binding section (around line 33). Cover the target table, resume/never-spawn, the failure message, and that channels are not checked.
  - Add an `owner` row to the fields table (around line 123).
- **`docs/configuration/config-reference.md`:**
  - `channels` row (around line 307): note the subset check is skipped for owner targets.
  - `owner` row (around line 315).
- **`internal/templates/skills/config-reference.md`** (served by `leo_skill`): add a one-line owner-target note.
- **`CHANGELOG.md` `[Unreleased]`:**
  - **Added:** owner targeting for persistent tasks.
  - **Changed:** a persistent task with `owner` and no `template` now runs in the owner agent instead of an implicit task-named agent.

### 10. e2e (required)

This path crosses a real daemon and tmux, so it needs e2e coverage. Add to `e2e/persistent_ensure_test.go`, next to `TestPersistentEnsureSpawnsMissingAgent`:
- `TestPersistentOwnerTargetInjectsExistingAgent`: pre-spawn the agent, suspend it, fire the task. The firing resumes the agent and injects.
- `TestPersistentOwnerTargetMissingFailsWithoutSpawn`: no agent session appears, and history shows the failure.

**Run only as:** `env -i HOME=$HOME PATH=$PATH TMUX_TMPDIR=$(mktemp -d) make e2e`. Never run it from a pane that has LEO_* variables in its environment.

## Integration gate (once, before the PR)

- Run `heavy make test`, `make lint` and the step-10 e2e command as background jobs.
- Never restart the production daemon. For a live check, use an isolated LEO_HOME test daemon.

## Open decisions (the spec does not settle these)

- **D1 – `notify_on_fail` when the owner is missing.**
  - Today the notify follow-up is enqueued into the same target with the same Ensure (`persistent.go:215`), so it fails the same way.
  - Persistent failures post no chat failure card; `postFailureCard` only runs on the oneshot path.
  - **Recommend:** for `TargetOwner`, skip the follow-up that can't succeed and post a chat failure card via `reportTaskFailure` (`runner.go:492`). `ResolveOwner` routes it to assistant with a Missing note.
  - **Alternative:** record history only. The spec's "surfaced via notify_on_fail" then does not hold.
- **D2 – prompt format and completion harness.**
  - `promptForPersistent` branches on `cfg.TaskHarness(task)`, not the owner agent's real harness. A claude task targeting a codex agent (or the reverse) gets the wrong marker/footer form, and completion correlation may break.
  - **Recommend:** for owner targets, read the owner's harness from its agentstore record (`leo run` already opens agentstore), falling back to the task harness. Add a run test for the mismatch case.
- **D3 – template switch on an owner-targeted agent.** With no code change, the switch is refused, as for template agents. **Recommend keeping that:** it is conservative, a harness change can break the channel footer, and it needs no code.
- **D4 – which fields warn.** The spec lists workspace, model and channels. `harness`, `harness_options`, `env`, `environments` and `dev_channels` are equally ignored for targeting. **Recommend warning on all of them.**
- **D5 – channels wording.** For an owner target, the task's `channels` still drive the delivery footer, so "ignored" is inaccurate. **Recommend** the warning say "not checked against the owner agent's plugins".

## Risks

- **Version skew.** A new `leo run` talking to an old daemon drops `MustExist`, and a missing owner would be spawned as a bare agent from a zero TemplateConfig. The release note should say a daemon restart is required; `leo update` already restarts the daemon.
- **Resuming an operator-stopped owner** is intended per the spec but differs from template targets. Call this out in the docs.
- **Owner name normalization.** The mismatch check compares raw strings, so `leo-foo` and `foo` won't match. The config package can't import `agent.NormalizeAgentName`.

## Orchestrator decisions (2026-12-01)

- D1: Accepted. Owner targets skip the notify_on_fail follow-up injection; a missing/unresumable owner posts a Leo Chat failure card instead.
- D2: Accepted. Marker/footer format comes from the owner agent's stored harness, not the task's.
- D3: Accepted. Owner-targeted agents are switch-refused like template agents.
- D4: Accepted. Warn on harness, harness_options, env, environments, dev_channels too.
- D5: Accepted. Warning wording: channels are "not checked", not "ignored".
- Risk (old daemon drops MustExist): accepted; release note says restart the daemon after upgrade.
