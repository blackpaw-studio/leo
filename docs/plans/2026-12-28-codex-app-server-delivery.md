# Plan: codex delivery over the app-server socket

Spec: `docs/specs/2026-12-28-codex-app-server-delivery.md` at f0e83b77. The spec wins on conflict.

## Findings that shape the design

- **Setting off is easy to keep identical.** `Codex.Args` output stays the same in both modes. The mode travels as an env entry from `Codex.Env`, which the agent record already stores and `StaleAgents` already diffs (`internal/agent/stale.go`).
- **The daemon cannot track threads alone.** `thread/started` is missed if the client connects after the TUI starts, or while the daemon is down. The wrapper connects first, outlives the daemon, and records the thread in a file.
- **The Stop hook must not settle codex captures.** `resolveCaptures` parses claude transcripts, so it finds no prompt in a codex rollout and drops the capture after 30 minutes (`internal/chat/capture.go`).
- **A steer probably fires no `UserPromptSubmit`** (hooks fire once per turn). A persistent task sent mid-turn would then never bind in `ObserveTurn`, time out, and send Ctrl-C to the user's turn.
- **Hooks from a new thread are dropped today** unless `procown` sees codex directly under the pane shell. The wrapper breaks that check, so the socket session has to vouch for the thread.
- **A dormant codex agent is woken through the claude paste path**, because `ResolveHandle` refuses stopped records (`agent_control_core.go:182`, `handlers_chat.go:start`).
- **Checked locally on 0.180.0, offline:** `initialize` returns `userAgent: "leo/0.180.0 (…)"`. `codex resume` and `codex fork` both list `--remote`. The generated schema has `thread/resume.excludeTurns`, `Thread.parentThreadId`, `Turn.status` and `capabilities.optOutNotificationMethods`.

## Decisions

**Config.** `harness_options.app_server: true` (codex only, bool, default off). It applies to supervised agents, including those behind persistent tasks. Headless runs and dispatches ignore it. `Codex.Env` returns `LEO_CODEX_APP_SERVER=1` only for `KindAgent && !Dispatched`. Changing it affects an agent at its next restart; until then the agent shows as stale. Conversations carry over both ways, since the rollouts are the same.

**Launch files.** Each launch gets a random 16-hex id under `<home>/state/codex/` (directory 0700):

| File | Purpose |
|---|---|
| `<id>.sock` | App-server socket, about 50 bytes for a normal home |
| `<id>.json` | Status written atomically by the wrapper: `mode` (`app-server` or `direct`), `reason`, `thread`, `used` |
| `<id>.lock` | flock held for the wrapper's lifetime, close-on-exec |

- A socket path over 103 bytes runs the agent direct and logs why.
- The socket path reaches the pane as `LEO_CODEX_SOCKET` through `tmux new-session -e`. Adoption reads it back the way `tmuxSessionBridge` does. It is set only for app-server launches and added to `scrubDispatchIdentity`.
- `Reap(launch)`: wait for the lock, up to 6 s. If the socket still answers, SIGKILL the kernel-reported peer pid (`internal/peercred`). Then unlink `<id>.*`.
- `Sweep(dir)` runs at daemon start and reaps only launches whose lock is free.

**Wrapper.** Hidden command: `leo codex-host --socket S --workspace W -- <codex> <today's args>`. The binary is `reportCmdOrDefault()[0]`. The shell wrapper, stderr file and exit-code file stay as they are.

1. Take the lock and translate the args with `SplitArgs`.
2. Start the server with `Setsid`, cwd = workspace, stdin null, output to the wrapper's stderr.
3. Within 10 s, require a connection, `initialize`, and version ≥ 0.180.0.
4. On any failure in 1–3: stop the server, write `mode: direct` with the reason, and `exec` codex with today's args. This is the "unsupported" fallback, so no separate version probe or cache is needed.
5. Start following threads, then start the TUI in the pane's own process group: `codex --remote unix://S -C W -c check_for_update_on_startup=false [resume|fork <id>]`.
6. When the TUI exits, run the server ladder: SIGTERM, 2 s, SIGTERM, 2 s, SIGKILL the group. Exit with the TUI's code, or 128+signal.
7. SIGHUP or SIGTERM: SIGTERM the TUI (SIGKILL after 2 s) alongside the same ladder. SIGINT is ignored; the TUI owns it.
8. If the server dies while the TUI runs: end the TUI and exit 70. The supervisor relaunches with `resume`.

**Argument split.** An unknown argument returns an error, which means direct mode.

| Today | Server | TUI |
|---|---|---|
| `resume X` / `fork X` | – | same |
| `-a never` | `-c approval_policy="never"` | – |
| `--sandbox M`, `--model M` | `-c sandbox_mode="M"`, `-c model="M"` | – |
| `--approve-for-me` | `-c` for `sandbox_mode="workspace-write"`, `approval_policy="on-request"`, `approvals_reviewer="auto_review"` | – |
| `-c K=V` | same | – |

**Lifecycle.**

| Event | Behaviour |
|---|---|
| Daemon restart, graceful restart | The session is adopted and the socket client reconnects. The drain busy check reads the pane, unchanged. |
| Stop, reset, restart, idle suspend, delete | `kill-session` (SIGHUP), then `Reap` before returning, so two servers never write one thread. Adds up to about 6 s, only in this mode. |
| Crash | `Reap`, then the existing backoff loop. |
| Rename | The session hangs off `procIdentity`, so nothing moves. |

**Client.** Use `github.com/coder/websocket`, already in `go.mod`, with an `http.Client` that dials the unix socket. One long-lived connection per launch.
- Reconnect 100 ms to 5 s; RPC timeout 10 s; read limit 64 MiB; delta notifications opted out.
- Unknown notifications are ignored.
- **Server-to-client requests (approvals) are never answered, not even with an error.** The TUI answers them.

**Current thread.** One pure reducer is shared by the wrapper and the daemon. It follows `thread/started`, and a change from not-active to active. It ignores threads that are ephemeral or have a `parentThreadId`. An unknown thread turning active is classified with `thread/read` first.
- The daemon connects, buffers notifications, reads the status file, then replays the buffer.
- The stored session id changes only once a thread is `used` (has had a turn), because `resume` fails without a rollout.
- For these launches cwd-based discovery is off, in `tmuxtui.maybeDiscover` and in the usage poller's `Latest` fallback. Direct launches keep both.

**Delivery outcomes.** `Session.Send(ctx, id, text) error`:

| Result | When | `leo_send_message` | Leo Chat |
|---|---|---|---|
| `nil` | Accepted, or found by `clientId` after a drop | 200 | `delivered` |
| `ErrNotSent` | Direct mode, no socket or thread, or an RPC error reply | Paste as today | Paste; no auto-capture |
| `ErrDeliveryUnknown` | Any failure after the write began and the lookup did not find it | 504, `code: delivery_unknown`, "may have arrived; do not re-send without checking" | `failed` plus a system note saying so; the capture is kept |

- Once the write starts, sending ignores caller cancellation and stays bounded by its own timeouts.
- No new chat state, so the apps need no update. If the message turns up later, `failed` becomes `delivered`.
- Message ids: `chat-<id>` (existing `deliveryRef`), `agent-<uuid>` from a peer, `web-<uuid>` from a person, `task-<uuid>`, `opening-<launch>`.

**Reply capture.** After a send, subscribe with `thread/resume {excludeTurns: true}`, retrying every 200 ms for up to 30 s. On `turn/completed`, on `status: idle`, and once after every attach, read `thread/turns/list {itemsView: full, limit: 20}`.
- Convert the finished turns to chat entries and run the existing `ResolveCaptures`, matching prompts by `clientId` instead of text.
- Run it only when the newest finished turn is `completed`. Interrupted and failed turns stay pending until the next completed one, which is what claude does today.
- `agent-` prompts count as injected, matching how the claude bridge delivers peers.
- `RemoveCapture` already allows one winner, so repeated triggers cannot post twice.

**Opening prompt, wake, tasks.**
- Opening prompt: sent once attached, if no session id is stored and the thread is not `used`. `ErrNotSent` pastes.
- Wake on message: after `Start`, wait up to 60 s for the session, send, and paste only on `ErrNotSent`.
- Persistent tasks: if the task opened its own turn, the hook path, timeout and abort stay as they are. If it steered a running turn, wait on the socket for that turn's end and return its result. A timeout there fails the task without aborting the turn.

## Units

| Unit | Depends on | Parallel with | Review |
|---|---|---|---|
| 1. Client and session | – | 3a | `review.concurrency` |
| 2. Option and wrapper | 1.1–1.3 | 1.4–1.6, 3a | `review.concurrency` (signals, process lifetime) |
| 3a. Chat rules (3.1–3.2) | – | 1, 2 | `review` |
| 3b. Supervisor and routing (3.3–3.8) | 1, 2, 3a | – | `review.concurrency` |
| 4. Docs and live acceptance | 3b | – | `review` for docs |

Parallel units use separate worktrees. Tests use a real unix socket, an injected clock, no sleeps and no real codex. New packages need the `testenv.Main` `TestMain`.

### Unit 1: `internal/codexapp`

**1.1 Fake server and connection.** Files: `wire.go`, `conn.go`, `apptest/server.go` (scriptable replies, drop before or after a reply, push notifications).
- API: `Dial(ctx, socket) (*Conn, error)`, `(*Conn).Call(ctx, method, params, out) error`, `OnNotify(func(method string, raw json.RawMessage))`.
- Failing tests: a call returns its own reply when replies arrive out of order; an unknown notification is ignored; **an approval request gets no response frame**; an oversized frame closes the connection without a hang; all pending calls fail when the server drops.

**1.2 Launch files.** File: `files.go`. API: `NewLaunch(dir)`, `Lock`, `WriteStatus`, `ReadStatus`, `Reap`, `Sweep`.
- Failing tests: a 104-byte path is refused; the directory is 0700; `Sweep` leaves a locked launch and removes a dead one; `Reap` kills an orphan server (a re-executed test binary) and unlinks its files.

**1.3 Thread reducer.** File: `follow.go`, pure plus a thin connection adapter.
- Failing table test: `/new`; ephemeral thread; subagent thread; an unknown thread turning active; **an already-active older thread changing flags after `/new` does not take over**; buffered replay ends on the newest thread.

**1.4 Session attach.** File: `session.go`. API: `NewSession(launch, deps)`, `Run(ctx)`, `Settled(ctx)`, `Current()`, `Owns(thread)`, `Close()`.
- Failing tests: reconnects after a server drop; adopting a launch with a free lock settles as direct; a thread change made while disconnected is picked up from the file; **no callback runs after `Close` returns**.

**1.5 Send.** API: `Send`, `Locate(ctx, id) (bool, error)`.
- Failing table test, one row per outcome above. Include: drop after the write with the item present (sent) and absent (unknown); caller cancelled mid-send; an RPC error (not sent).

**1.6 Turn reading.** API: callback `OnTurns(ThreadTurns)`, `Rescan()`, `AwaitTurn(ctx, id) (Turn, opened bool, error)`.
- Failing tests: "no rollout found" retried until it succeeds; a turn that ended before the subscription is still reported; concurrent triggers never run two reads at once; the final text prefers `phase: final_answer` and otherwise takes the last assistant message.

Verify: `go test -race -count=3 ./internal/codexapp/...`

### Unit 2: option and wrapper

**2.1 Option.** Files: `internal/harness/codex/options.go`, `codex.go` (`Env`), the `BuildTemplateArgs` comment in `internal/agent/args.go`.
- Failing tests: `app_server` decodes only a bool; schema and decoder agree (`TestOptionsSchemaMatchesDecodeOptions`); `Env` is nil for tasks, dispatches and unset; **`Args` is byte-identical with the option on and off**; `StaleAgents` reports the toggle.
- Regenerate the golden: `go test ./internal/web -run TestConfigAPIGolden -update`.

**2.2 Argument split.** File: `internal/harness/codex/appserver.go`. API: `SplitArgs(args) (server, tui []string, err error)`, `MinAppServerVersion`.
- Failing tests: one row per table entry; an unknown flag errors; **every argv `Codex.Args` can produce splits without error**, across all permission modes, with resume and fork.

**2.3 Wrapper.** Files: `internal/codexhost/host.go`, `internal/cli/codex_host.go` (hidden). API: `Run(ctx, Spec, Deps) (exitCode int, err error)`, with process start, signals, clock and exec injected.
- The fake codex is the re-executed test binary.
- Failing tests: the client follows before the TUI starts; the TUI's exit code is returned; each ladder step in order under the fake clock; SIGHUP stops both children; an old version, a missing subcommand and a server that never listens each exec today's args with a recorded reason; server death ends the TUI with code 70.

Verify: `go test -race ./internal/codexhost/... ./internal/harness/codex/... ./internal/agent/... ./internal/web/schema/... ./internal/cli/ -run 'Codex|Option|Stale|Golden|Host'`

### Unit 3: chat, supervisor, routing

**3.1 Capture by reference.** Files: `internal/chat/capture.go`, `prompts.go`.
- Add `TranscriptEntry.ref`, `TurnItem`, and `Service.OnTurns(agent, items, last)`. Share the settle loop with `resolveCaptures`. Only captures whose ref appears in the items are decided; unmatched ones older than 24 h are dropped.
- Failing tests: one reply for one message; suppressed after `leo_chat_post`; two chat messages in one turn give one reply, on the later; a peer message mid-turn does not cut the reply; the same turns delivered twice post once; identical texts match by ref; a `failed` message becomes `delivered`. Existing capture tests pass unedited.

**3.2 Delivery contract.** File: `internal/chat/service.go`.
- `Deliverer.Deliver` returns `(captured bool, err error)`. Add `chat.ErrDeliveryUnknown` and `Options.Locate`.
- `recoverPending` settles in the background when `Locate` applies: found gives `delivered`, otherwise `failed` with the "unconfirmed" note.
- Failing tests: unknown keeps the capture and posts the note; a paste fallback removes the capture; shutdown mid-send leaves the message pending with its capture; recovery covers found, not found and unavailable.

**3.3 Launch and adoption.** Files: new `internal/service/codex_launch.go`, small hooks in `process.go` and `identity.go`.
- The slot is created in `SpawnAgent`, before the identity is published, so a send right after `Start` waits instead of guessing.
- Failing tests: **setting off gives the same `new-session` argv as today**; on gives the wrapper command and socket env; adoption reuses the socket, and rejects a path outside `state/codex`; stop returns only after the server is gone; a late thread callback cannot restore an id that `Reset` cleared.

**3.4 Opening prompt.** Same file, plus `SessionHandle.SessionIDTracked` honoured by `tmuxtui.maybeDiscover`.
- Failing tests: sent once over the socket; not repeated after adoption; direct mode calls `drv.Start` exactly as today; no cwd discovery in app-server mode.

**3.5 Web routing.** Files: `internal/web/agent_control_core.go`, `handlers_chat.go`, `web.go`, `internal/daemon/server.go`.
- Add a `CodexRouter` option wired like `WithBridgeLaunches`, and one shared helper used by `messageAgentAs`, `wakeAndDeliver` and `chatDeliverer.start`.
- Live HTTP sends wait at most 12 s for the session, to stay under the 30 s write timeout.
- Failing tests: for live, starting and dormant agents, nil never pastes, not-sent pastes once, unknown never pastes and returns 504 with the code; no router call when the setting is off.

**3.6 Replies and hooks.** Files: new `internal/web/codex_replies.go`, `handlers_attention.go`, `codex_usage.go`, `internal/observe/codexpoller.go`.
- Convert `ThreadTurns` to `TurnItem`. Register the handler at web start and call `Rescan` then.
- `isAgentHookSession` also accepts a thread the session `Owns`. A Stop hook skips capture for agents with an attached session.
- Failing tests: interrupted then completed follows claude's superseded rule; a hook from the new thread after `/new` is accepted, a foreign session is not; the poller does not guess by cwd for these agents.

**3.7 Persistent tasks.** File: `internal/service/codex_launch.go`, wrapping `taskInjector` at `process.go:1134`.
- Failing tests: opened turn returns `nil, nil`; steered turn returns that turn's result; a steered timeout never calls the aborter; not-sent uses the existing paste; unknown fails the task without a paste.

**3.8 Startup sweep.** Call `Sweep` after `RestoreAgents`. Failing test: a surviving launch is untouched and a dead one is removed.

Verify: `go test -race ./internal/chat/... ./internal/service/... ./internal/web/... ./internal/daemon/... ./internal/observe/... ./internal/harness/...`

### Unit 4: docs and merge gate

- `docs/configuration/harnesses.md` and `config-reference.md`: the option, minimum version, restart to apply, fallback, and the `/resume` limitation from the spec.
- `docs/configuration/chat.md`: line 83 (codex replies are captured in this mode) and `delivery_unknown`.
- Repo `CLAUDE.md`: the two new packages.
- Gate: `make lint`, `make test`, then `env -i HOME="$HOME" PATH="$PATH" TMUX_TMPDIR="$(mktemp -d)" make e2e`.

## Live acceptance

Run as a script from the scratch directory. Never use `leo service start|stop|restart`, which act on production.

1. Set up a short scratch root `R` with a `$R/bin/leo` build, `$R/home/leo.yaml` (own web port, a chat-enabled codex template with `app_server: true` and `env: CODEX_HOME: $R/codex`), and `TMUX_TMPDIR=$R/tmux`. Log in to `$R/codex` with `codex login`, taking the key through `op run`. Do not copy the production auth file.
2. Start with `env -i HOME PATH TERM LANG LEO_HOME=$R/home TMUX_TMPDIR=$R/tmux $R/bin/leo service --supervised -c $R/home/leo.yaml`. Record its pid.
3. **Draft:** type a draft without Enter and send a chat message. The message runs and the draft is intact.
4. **Mid-turn:** start a `sleep 20` turn, then send "also say pineapple". The same turn's reply contains it.
5. **Reply once:** exactly one outgoing chat message, and no `leo_chat_post` in the turn. Repeat with a prompt that makes codex call `leo_chat_post`: no captured copy.
6. **`/new`:** the next message lands in the new thread, and `agents.json` holds the new id after that turn.
7. **Daemon restart:** kill the recorded pid mid-turn and start it again. That turn's reply arrives once, and a new message goes over the socket (log line, draft intact).
8. **Down-time `/new`:** repeat step 7 with `/new` typed while the daemon is down.
9. **Wake and tasks:** suspend and message the agent; spawn with an opening prompt; run a persistent task while idle and while busy.
10. **Not in the spec's live checks, so confirm here:** Escape interrupts a turn Leo started; `approve-for-me` settings on the server; `fork` with `--remote` (agent copy); `excludeTurns` still delivers `turn/completed`; a mid-turn stop leaves no codex process.
11. **Fallback:** put a stub `codex` that reports 0.170.0 first on `PATH`. The agent runs direct and the log gives the reason.
12. **Setting off:** the pane command and `new-session` env match a build of `main`, and chat behaves as before.
13. Clean up: stop the agents, kill the recorded pid and the private tmux server by its socket, check no process has `$R` in its arguments, delete `$R`.

## Risks

- **Protocol changes.** The app-server is experimental and only 0.180.0 is verified. Failures before sending paste; failures after sending report unknown.
- **`fork` or `approve-for-me` may misbehave in step 10.** Make `SplitArgs` return an error for that case, so those launches run direct. No redesign needed.
- **A server crash loses the composer draft**, because the wrapper exits and relaunches. Restarting only the server is a possible follow-up.
- **A crash within 15 s of a resumed launch clears the session id.** That is today's rule for codex; the wrapper's own startup failures avoid it by running direct.
- **Wrapper killed with SIGKILL** leaves a server behind until the next relaunch, stop or daemon start reaps it.
- **A reply more than 20 turns back** when the daemon reconnects is not captured.

## Decisions for the owner

None.
