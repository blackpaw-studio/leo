# API Clients

An **API client** is an agent Leo does not supervise — typically running in a
container, on another machine, or inside CI — that needs to message a Leo agent
or post into its chat thread. It authenticates with a bearer token of its own,
scoped to exactly that.

```yaml
api_clients:
  docker-scout:
    can_message: [rocket]      # start a turn in rocket
  pipe:
    can_post: ["pipe-*"]       # drop text into a chat thread, no turn
```

The two scopes are independent: `can_post` never grants `message`, and
`can_message` never grants `chat/post`. A client needs at least one.

This is not the same thing as the `client:` section, which configures *this*
machine's CLI as an SSH client of a remote leo daemon. Different direction,
different job.

## Why not just hand it the agent token

Leo already has a token for agents — `agent.token`, exported to every spawned
agent as `LEO_API_TOKEN`. It is unscoped: it works on every `/api/*` route and
every agent's message route. That is appropriate for an agent Leo started
itself, running as the same user, on the same machine.

A container is a different case. Its token sits in an image layer or a compose
file, somewhere Leo cannot see, and if it leaks it carries the whole fleet:
spawn, stop, run tasks, message anyone. An API client token is **default-deny**
— one route, the targets you name, nothing else.

## Creating one

```bash
leo client add docker-scout --can-message rocket
leo client add pipe --can-post 'pipe-*' --can-post wharf
```

`--can-message` and `--can-post` are repeatable and take agent names or globs.

This writes the `api_clients` entry, generates a token at
`~/.leo/state/clients/docker-scout.token` (mode 0600), and prints it once.

```bash
leo client list          # names, allowed targets, whether the token file exists
leo client rm docker-scout
```

`add` and `rm` reload a running daemon, so a new client works and a removed one
loses access (401) immediately, with no restart. If the daemon is not running,
the change applies when it next starts. If the reload fails, the command says
the change was saved but is **not active** (or **not revoked**); run
`leo service reload` once the daemon is healthy. Editing `leo.yaml` by hand
takes effect on `leo service reload`.

## What the token can do

Up to three things:

```
POST /web/agent/<target>/message     # target matches can_message
POST /web/agent/<target>/chat/post   # target matches can_post
GET  /web/client/agents              # list the agents can_message allows
```

`GET /web/client/agents` returns `[{"name": "...", "status": "..."}]` for the
agents the token may message, and nothing else about them (no workspace,
template or repo). A client with no `can_message`, or one that matches nothing,
gets the same `200` with `[]`, so the route cannot be used to probe for names
outside its scope. It is what `leo_list_agents` with a `host` calls on a peer
(see [Leo-to-Leo peers](#leo-to-leo-peers)).

Everything else is refused with 403 —
every `/api/*` route, every other agent verb (`interrupt`, `send`, `stop`), the
whole browser UI, and `/login`. The check runs before the request reaches the
middleware the operator and agent tokens use, so there is no path by which a
client token falls through to them.

`can_message` and `can_post` entries match the literal path segment, exactly or as a glob
(`scout-*`). Unlike [template permissions](permissions.md), **an empty list
denies everything** and is rejected at config load. The inversion is
deliberate: an empty allowlist meaning "unrestricted" is a safe default for an
agent Leo spawned, and the wrong one for a token living outside Leo.

## Posting into a chat thread

`chat/post` stores a message in `<target>`'s [Leo Chat](chat.md) thread and
pushes it to paired devices, exactly as the agent's own `leo_chat_post` would.
It injects no turn and wakes no agent, so a pipeline can notify without costing
a model call.

```bash
curl -X POST http://leo:8370/web/agent/pipe-cam/chat/post \
  -H "Authorization: Bearer $TOKEN" \
  -d '{"from": "pipe", "text": "cam offline"}'
# {"ok":true,"data":{"id":"01J…"}}
```

`from` follows the same rule as `/message`: the client's name, or
`<name>#<session>`. `text` is required and capped like `leo_chat_post`;
newlines and tabs are kept (chat renders Markdown) and other control
characters are stripped. Attachments are not supported.

| Status | Meaning |
|---|---|
| 200 | stored; `data.id` is the message id |
| 400 | bad `from`, empty or oversized text, invalid JSON |
| 401 | missing or unknown token |
| 403 | target outside `can_post`, wrong scope, any other path, method or `/api` route |
| 404 | target is in scope but is not a known agent |
| 503 | Leo Chat is not available on this daemon |

Scope is checked before the agent is looked up, so a client cannot probe which
agents exist outside its `can_post`. The stored message carries
`"sender": "client:<name>"` (never the `#session` suffix), and the push body is
prefixed `<name>: `.

## Sender identity is enforced, not asserted

Every request must carry a `from` that the client is entitled to claim:

```json
{"text": "build finished", "from": "docker-scout#ses_00274ca11ffe"}
```

`from` is either the client's own name or `<name>#<session>`, where the suffix
carries the caller's own session id so a reply can be addressed back to it
(bounded to 128 characters of `[A-Za-z0-9_.-]`). Anything else is a 400.

The daemon then **rewrites the message body** before delivery, stamping the
authenticated identity on it:

```
[message from docker-scout#ses_00274ca11ffe] build finished
```

This is not cosmetic. Leo types the message text verbatim into the target's
pane and never renders `from` there, so a client that controlled the text could
otherwise write its own `[message from ...]` line and impersonate another
sender to the receiving agent. The daemon strips an embedded prefix and
collapses newlines (which would submit the turn early) for the same reason.

Unlike template permissions — a guardrail enforced inside the agent's own
process — this is a boundary enforced by the daemon against a party it does not
trust.

## Agent usage fields

`GET /api/v1/state` agents carry a `usage` object, and the `agent_usage` SSE
event (and the `usage` of a turn-completed event's context) carries the same
shape. Every field after `context` is optional: a harness that cannot report
one omits it, and every value is raw (no formatting, no thresholds).

| Field | Meaning | Source | Harness |
|---|---|---|---|
| `session_id`, `session`, `incarnation` | token and cost totals (`cost_usd` is omitted when the harness reports no cost) | bridge turn reports; codex: the rollout's token counts; pi, antigravity, opencode: the session's own record (see below) | claude, codex, pi, antigravity, opencode |
| `context {tokens, window, percent}` | context window fill | host `usage()`; codex: the last request's `total_tokens` over `model_context_window` (the codex TUI's own figure, no baseline) | claude, codex |
| `context.breakdown {system, tools, mcp, memory, messages}` | token estimate per category (`used` rows of the host's `/context` summary) | host `usage({breakdown:'summary'})` | claude |
| `context.compact_at` | auto-compact threshold as a fraction of the window; omitted when auto-compact is off | same summary, threshold ÷ window | claude |
| `model` | model the session observed (the `Agent.model` field stays the configured one) | host `session.model()`; codex: the rollout's `turn_context`; pi: the last assistant message's `model`; antigravity: the last response's `model`; opencode: the last finished step's `modelID` | claude, codex, pi, antigravity, opencode |
| `effort` | thinking effort of the main loop | bridge `effort` reports; codex: the rollout's `turn_context` | claude, codex |
| `rate_limits [{kind: five_hour\|seven_day, percent_used, resets_at}]` | the account's limit windows (`resets_at` RFC3339 UTC, omitted when the host gave none); omitted for API-key or gateway sessions | host `usage().rateLimits`; codex: the rollout's `rate_limits`, windows mapped by length (300 min → `five_hour`, 10080 min → `seven_day`; any other window is dropped) | claude, codex |
| `git {added, removed}` | `git diff HEAD --shortstat` of the agent's workspace, polled every 10 s | daemon | claude/codex agents with usage |

`git` is read by the daemon, not the harness: one call per workspace, at most
four at a time, 5 s timeout, `GIT_OPTIONAL_LOCKS=0`, no textconv or external diff drivers. A failed call keeps the previous value. It is absent for a
workspace that is not a repository or has no commit yet.

Codex agents report no bridge; the daemon reads usage from the agent's rollout
file (`$CODEX_HOME/sessions/…/rollout-*-<session id>.jsonl`) every 10 s, so the
agent's `bridge` field is absent and `cost_usd` is omitted from `session` and
`incarnation`. The rollout is found by the session id leo stored for the agent,
which exists only after leo delivers its first message; before that, the one
rollout whose cwd is the agent's workspace and whose session started after
the agent did is used (nothing when it is ambiguous, or when another agent
already reads it; it is re-checked every minute). A codex agent shows
nothing until its first turn. `incarnation.tokens` counts the rollout's token
deltas stamped since the agent's current process started. `/new` typed inside
codex leaves the stored id on the old rollout until leo next stores one.

Pi, antigravity and opencode agents report no bridge either, and no `context`,
`effort` or `rate_limits`: the daemon reads each agent's own session record every
10 s and fills `session_id`, `session`, `incarnation` and `model`. Tokens are
input plus output (pi and opencode count cache reads and writes as input, and
opencode counts reasoning as output; antigravity reports its cache reads apart,
so they are not counted).

| Harness | Record read |
|---|---|
| pi | `<agent dir>/sessions/<cwd>/<time>_<session id>.jsonl`; `cost_usd` is pi's own |
| antigravity | `~/.gemini/antigravity-cli/brain/<conversation id>/.system_generated/logs/transcript_full.jsonl`; no cost |
| opencode | `step-finish` parts in opencode's SQLite database (`~/.local/share/opencode/opencode.db`), opened read-only; `cost_usd` is omitted, since opencode records 0 for models it cannot price |

`incarnation` counts the record's entries stamped since the agent's current
process started (with a 2 s clock-skew allowance); `session` counts the whole
session. An agent shows no usage until leo has stored its session id and the
record exists. A record that cannot be read keeps the last reading of the same
session; a new session id starts the totals over. opencode's database schema is
opencode's own, so a change there makes its agents show no usage rather than a
wrong figure.

## Agent brief

With `brief.enabled` set, an agent's `/api/v1/state` row carries `brief` (`goal`, `status`, `decisions`, `open`, `updated_at`) and `/api/v1/events` carries `agent_brief` events. **Neither is visible to an API-client or agent token**: the field is cleared from their rows and `agent_brief` is withheld from their streams, as for the other conversation-derived text below. See [Agent Brief](agent-brief.md).

## Agent attention and held work

A `needs_input` attention's `reason` is `{kind, tool?, detail?, input?}`. For `kind: "permission"`, `detail` stays the one-word summary (a Bash command's first word) and `input` is the most useful argument of the call: the full Bash command, a file tool's path, a search's pattern and where it looks, or a fetched URL without credentials, query or fragment. `Write` and `Edit` give their path only, never the content. `input` is escape-stripped, control characters folded to spaces, clamped to 500 characters, and omitted when there is none. It carries what a Leo Chat permission row already shows. Callers on the shared agent token (and API-client tokens) get `reason` with only `kind` and `tool` (neither `detail` nor `input`, since `detail` carries an AskUserQuestion's text), and no `attention.preview`, `current_action.detail`, task `title` or `status`, or `agent_turn_completed.preview`, on `/api/v1/state` and `/api/v1/events` (the state and kind of each agent stay); the operator token, a paired device, an SSO identity and the unix socket get it.

Every `attention` carries `at`, the daemon-clock time (RFC 3339) of the last state change; it is omitted only for an attention the daemon has no stamp for. `at` survives a daemon restart with the rest of an at-rest attention. A turn that fails (a `StopFailure` hook) moves the agent to `errored` with the clamped error text in `preview` (`Turn failed` when the hook carried none), where it used to read `finished`; an `errored` without a `preview` is a harness exit or failed relaunch. The `attention.turn_failed` hello feature advertises this: `errored` with a `preview` is a recoverable failed turn (the agent is alive and the next prompt clears it), unlike the harness-exit `errored`. While it stands, the bridge's `turn.complete` for that turn does not turn it back into `finished`; a bridge that reports first leaves a `finished` (and its push) already out before the failure arrives, and the failure then replaces it. The `errored` push alert carries that text as its body, and a failed turn still pushes while either `push.errored` or `push.finished` is on.

`attention.state` on `/api/v1` agents (and `agent_activity` events) goes `finished` when a turn ends, unless the agent still has work running. Then it stays `working`, and `attention.outstanding` says why:

```json
{"state": "working", "outstanding": {"dispatches": 0, "subagents": 1, "tasks": 2}}
```

- `dispatches`: leo dispatches the agent started that have not finished.
- `subagents`: native background subagents still running.
- `tasks`: background tasks the last turn left running (`Bash` with `run_in_background`, `Monitor`, and so on). It is the sum of the bridge's `pending.tasks` on that `turn.complete`, and is omitted when 0, so existing output is unchanged.

Rules for the `tasks` hold:

- Only `pending.tasks` hold. `pending.wakeups` (session crons and timers) never do: waiting on a timer is idle.
- `pending` is read on every `turn.complete` and replaces the previous count; it never carries over to a later turn.
- The hold drops at the next `turn.start` (the task's wake turn or a user prompt), at `session.end`, when the turn is interrupted (an aborted `turn.complete` ignores its `pending`, and so does a native-hook `Interrupt`; the web, API and `leo_interrupt` paths end in one of those two), and when the agent stops or its launch changes. That turn's own `turn.complete` then decides again: `finished`, or held again if tasks remain.
- Never-ending tasks (dev servers, watchers) hold too, and a task that never wakes the session keeps the agent `working` until one of the releases above. `Working` is accurate for live work, so there is no per-type exclusion.
- A needs-input prompt answered during a hold keeps the hold.

### Across a daemon restart

An agent at rest keeps its attention when the daemon restarts. `finished`, `needs_input` and `errored` (with their `reason` and `preview`) are written to `state/attention.json` under the leo home as they happen, together with the launch's attention token. On a restart the daemon adopts each surviving session and restores that record only when its stored token equals the adopted launch's token, so a fresh launch, a reset or a recreated agent starts `unknown`.

- `working` is never restored: it comes back `unknown`, so a lost `Stop` hook cannot leave an agent stuck as working. The next hook (for example `UserPromptSubmit`) sets the real state.
- Restored attention is served at a revision above anything served before the restart, on `/state` and the event stream. The file also keeps a revision ceiling for this.
- The JSON shapes and the boot id are unchanged: a new boot id still means "re-baseline from `/state`". Restoring publishes no `agent_activity` event, so it does not re-send push notifications.
- A `Stop` hook that fires while the daemon is down is lost; the agent shows its pre-restart state until its next hook.
- A missing or corrupt `attention.json` is logged and ignored; every agent then starts `unknown`.

## Reachability

Two settings decide whether a client can reach the daemon at all, and both fail
with **403 — the same status a scope denial returns**:

- `web.bind` defaults to `127.0.0.1`, so nothing outside the host can connect.
  A container needs an address it can route to.
- `web.allowed_hosts` must list the host or IP the client connects to, or the
  Host check rejects the request *before the token is looked at*. The `Host`
  header must also carry a port matching the listener — `Host: leo:8370` passes
  where a bare `Host: leo` does not, so a reverse proxy that rewrites or drops
  the port will be refused.

```yaml
web:
  enabled: true
  port: 8370
  bind: 0.0.0.0
  allowed_hosts: [host.docker.internal, 192.0.2.10]
```

`leo client add` prints a reminder when the current config would not be
reachable. If a client is getting 403 on a target you know is allowed, check
these before suspecting the token — the response body tells the two apart:

```
HTTP/1.1 403 Forbidden          HTTP/1.1 403 Forbidden
forbidden host                  {"ok":false,"error":"client \"docker-scout\" is not
                                 permitted to message \"infra\""}
   ^ Host/bind problem              ^ genuine scope denial
```

## Verified end to end

The boundary was exercised from a real Docker container against a live daemon
(`--add-host=host.docker.internal:host-gateway`, `web.bind: 0.0.0.0`,
`allowed_hosts: [host.docker.internal]`):

| Request from the container | Result |
|---|---|
| `POST /web/agent/rocket/message` (allowed) | reaches the handler |
| `POST /web/agent/infra/message` | 403 |
| `POST /web/agent/rocket/interrupt` | 403 |
| `POST /api/agent/spawn`, `GET /api/agent/list`, `GET /api/v1/state` | 403 |
| `GET /` | 403 |
| `from: rocket#ses_x` (forged) / `from` absent | 400 |

## Leo-to-Leo peers

One Leo host can message agents on another with the same `leo_send_message`
tool, addressed `agent@host`. It rides on this page's machinery: the sending
host is an API client of the receiving one. Nothing new runs on the receiver
except two additive settings, `peer: true` and the `GET /web/client/agents`
route above.

```
Dionysus agent "scout"  ──leo_send_message to="rocket@laptop"──▶  laptop daemon
   (MCP process, uses client.hosts.laptop)                          api_clients.dionysus
                                                                    can_message: [rocket]
                                          [message from scout@dionysus] hi  ──▶  rocket
```

### Receiver: the laptop

The laptop must be reachable over HTTP from Dionysus, which takes
[`web.bind` and `allowed_hosts`](#reachability). Name the address Dionysus will
put in `api_url`:

```yaml
# laptop: ~/.leo/leo.yaml
web:
  enabled: true
  port: 8370
  bind: 0.0.0.0                       # or the laptop's LAN IP
  allowed_hosts: [laptop.local, 10.0.4.7]

api_clients:
  dionysus:                           # named after the SENDING host
    can_message: [rocket]             # default-deny, as for any client
    peer: true                        # render senders as agent@host
```

```bash
leo client add dionysus --can-message rocket   # prints the token once
```

(`leo client add` writes the entry; add `peer: true` to it in `leo.yaml`, then
`leo service reload`.) Name the entry after the sending host: that name is
what a recipient sees after the `@`.

`peer: true` is a receiver-side setting a client cannot assert. It changes only
how that client's messages are labelled: `[message from scout@dionysus] hi`
instead of `[message from dionysus#scout] hi`, so the recipient can reply to
the exact string it was shown. Every other client keeps the `name#session`
form.

### Sender: Dionysus

Put the laptop's address and the token in `client.hosts`. The token should be a
[secret reference](secret-env.md) so the shared config never holds it:

```yaml
# dionysus: ~/.leo/leo.yaml
client:
  hosts:
    laptop:
      ssh: evan@laptop.local          # optional; only for `leo agent --host laptop`
      api_url: http://laptop.local:8370
      api_token: {secret: file, path: ~/.config/leo/laptop.token}   # 0600 file holding the token
      api_client: dionysus            # optional; defaults to the lowercased short hostname
```

| Key | Meaning |
|---|---|
| `api_url` | Base URL of the peer's web listener. `http` or `https`, no credentials, query or fragment. |
| `api_token` | The token the peer issued for this host. A literal or a [secret reference](secret-env.md); set together with `api_url`. `leo validate` checks the reference. |
| `api_client` | This host's name in the peer's `api_clients`. Defaults to the lowercased short hostname, so it must match the entry you created there. |

The host key (`laptop`) is what an agent writes after the `@`, so it cannot
contain `@`.

An agent on Dionysus can now do:

```
leo_send_message  to="rocket@laptop"  message="deploy finished"
leo_list_agents   host="laptop"        # the agents it may message there
```

The request goes from the agent's own MCP process, as
`POST <api_url>/web/agent/rocket/message` with the token as a bearer and
`from = "dionysus#scout"`. The MCP process does not read `leo.yaml`; it asks
the local daemon (`GET /api/remote-host/laptop`, agent or operator token only)
to resolve the host and the token. That is the same trust as the agent reading
`leo.yaml`, and the token is never logged or put in an error.

### Replying

The recipient sees `[message from scout@dionysus] hi` and can answer with
`leo_send_message to="scout@dionysus"`. That needs the mirror image: a
`client.hosts.dionysus` entry on the laptop, and a `laptop` entry in
Dionysus's `api_clients` (`can_message: [scout]`, `peer: true`) with its own
token. Each direction has its own token, and each host decides independently
which of its agents the other may reach.

### What to know

- **Permissions.** The receiver's `can_message` is the boundary. A template's
  own `can_message` also applies on the sender, matched against the full
  `agent@host` string, and only entries containing `@` can match a remote
  target (`coder-*` or `*` does not authorize `coder-x@laptop`; `*@laptop`
  does). An unrestricted template is still unrestricted.
- **Failures are explicit.** An unknown host, a host with no `api_url`, a
  rejected token (401), a target outside the peer's `can_message` (403), an
  unknown agent (404), an unreachable peer, and a peer that does not answer in
  10 s each return a clear error to the agent. There is no queue and no retry:
  a sleeping laptop fails the send, and the agent decides whether to try again.
  A timed-out send may still have been delivered.
- **One line.** The receiver flattens newlines in the text (see
  [Sender identity](#sender-identity-is-enforced-not-asserted)), so a remote
  message arrives as a single line.
- **No redirects.** The bearer token is sent only to `api_url`. A redirect is an
  error, not followed.
- **Dispatch subagents** (`leo_dispatch` children) cannot message another host.
  Their orchestrator can.
- **macOS.** The request comes from the agent's MCP process, so a laptop sending
  to a peer on the LAN needs the Local Network permission that agents inherit
  from the daemon's foreground tmux (see `leo doctor`).

## Two-way messaging

Leo delivers *into* the client's message; it does not deliver *to* the client.
Replies are the client's own problem, and the usual shape is:

1. The external agent includes an address it can be reached at — its own
   session id, a callback URL, a queue name — in the `from` suffix.
2. The Leo agent reads that address out of the delivered
   `[message from <client>#<address>]` prefix and answers over whatever
   transport the client speaks.

That keeps Leo out of the business of knowing how any particular external agent
receives things. If you want a Leo agent to answer automatically, give it a
skill describing that transport.

A worked example — a containerized opencode agent whose plugin sends the
session id as the address, with the Leo agent replying via opencode's
`POST /session/<id>/prompt_async` — is written up in
[the design spec](../specs/2026-08-13-external-agent-messaging.md). The
container-side glue is deliberately not shipped here: it tracks another tool's
unversioned API, and Leo should not carry that.
