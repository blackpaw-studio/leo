# Leo Chat

Leo Chat is a message thread per agent between you and your agents, served by
the daemon for the Leo iOS and Mac apps. The daemon owns the state; apps are
clients. Messages live in SQLite at `~/.leo/state/chat.db` and are kept
indefinitely; attachments live under
`~/.leo/state/chat/attachments/<agent>/<id>/<name>` and are pruned after 90
days (the row stays, marked unavailable). The database is versioned
(`PRAGMA user_version`) and upgraded in place, each step in a transaction, when
the daemon opens it; a database from a newer leo is refused.

## Config

```yaml
chat:
  whisper_model: ~/.leo/models/ggml-large-v3-turbo.bin
  permission_timeout: 120s
  question_timeout: 1h

tasks:
  daily-news:
    owner: assistant
```

| Field | Default | Description |
|-------|---------|-------------|
| `chat.whisper_model` | unset | whisper.cpp ggml model used to transcribe voice notes. Unset or missing: a voice note is delivered with a "transcription failed" note. |
| `chat.permission_timeout` | `120s` | How long a Claude permission prompt waits for an answer from chat (at most `1h`). |
| `chat.approve_denied_actions` | `true` | Post a card when auto mode denies an agent's tool call, and let an approved call run once. Needs an agent relaunch to take effect; see [Denied actions](#denied-actions). |
| `chat.question_timeout` | `1h` | How long an `AskUserQuestion` [questions card](#questions-cards) waits for an answer from chat (at most `1h`, the hook's ceiling). Longer than the permission wait because questions are often answered from a phone. |
| `tasks.<name>.owner` | see below | Agent whose thread gets this task's cards. Validated as an agent name only; agents are runtime state, resolved when the card posts. |
| `push.chat` (defaults and templates) | on | Whether an agent's chat messages push to paired phones. |

A task's owner, when `owner` is unset: a `runtime: persistent` task's own
agent; otherwise the agent whose workspace equals the task's workspace;
otherwise `assistant`. An `owner` that names no agent posts to `assistant`
with a system note naming it.

### Voice notes

Transcription runs locally: `ffmpeg` converts the note to 16 kHz WAV and
`whisper-cli` (whisper.cpp) transcribes it. Both and the model are optional,
and `leo doctor` reports them. With Homebrew:

```bash
brew install whisper-cpp ffmpeg
mkdir -p ~/.leo/models
curl -L -o ~/.leo/models/ggml-large-v3-turbo.bin \
  https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-large-v3-turbo.bin
```

then set `chat.whisper_model`. No restart is needed.

## Delivery

A message you send is stored `pending`, transcribed if it is a voice note,
then delivered as a user turn, stopping at the first route that works: the
claude mod bridge, the agent's peer inbox, or a tmux paste. A codex agent in
[app-server mode](harnesses.md#app-server-mode) gets it over its app-server
socket, with the paste as fallback. A stopped agent is started first, with a
"Starting…" note in the thread. The agent sees:

```
[Leo Chat] <text or transcript>
Attachments: /abs/path/a.png, /abs/path/b.pdf
In reply to task daily-news run <run id> (<time>): <card text, up to 1500 characters>
```

A reply to an ask reads `In reply to your leo_chat_ask <id> (<time>): <question>`
instead, followed by an `Answer: {…}` line once the ask is answered (see
[Ask lifecycle](#ask-lifecycle)).

On success the message is `delivered`; on failure it is `failed`, with a
system note saying why. A message still `pending` when the daemon restarts
is `delivered` if it waits in the agent's bridge outbox, which delivers it
after the restart. For a codex agent in app-server mode, leo looks for it in the
conversation: it is `delivered` if it is there and unconfirmed (below) if not.
Otherwise it is marked `failed` with a note to send it again, never replayed
twice.

**Unconfirmed deliveries.** If the connection to a codex app-server drops while
a message is being sent, leo looks for the message in the conversation. When
that does not settle it, the message is marked `failed` with the note "Delivery
unconfirmed: the message may have arrived. Check before sending it again." Leo
does not retry it. If it did arrive, the reply is still captured. Outside Leo
Chat, the same case makes `leo_send_message` fail with "may have arrived; do not
re-send without checking", and the message endpoints answer `504` with code
`delivery_unknown`.

**Replies.** For Claude agents the daemon captures the reply: on the agent's
`Stop` hook it finds the delivered `[Leo Chat]` prompt in the transcript and
posts that turn's last assistant message. It posts nothing when the agent
called `leo_chat_post` during that turn, when another prompt (a message, a task,
a task-notification) took over the turn, or when the reply is empty. A prompt
not yet in the transcript, for example one queued behind a running turn,
waits up to 30 minutes.

For codex agents in [app-server mode](harnesses.md#app-server-mode) the daemon
captures replies by the same rules, reading finished turns from the app-server
instead of a hook. Other codex agents, and opencode agents, reply with
`leo_chat_post`.

In app-server mode leo also posts a note in the agent's thread when codex is not
using the permissions leo asked for. It names the expected and actual sandbox,
approval policy or approvals reviewer. With `permission_mode: approve-for-me`
these stay in force after `/new` and `/clear`, unlike without `app_server`. See
[App-server mode](harnesses.md#app-server-mode).

## Agent tools

Supervised agents and task runs get seven MCP tools; `leo_dispatch`
subagents are refused.

| Tool | Arguments | Result |
|------|-----------|--------|
| `leo_chat_post` | `text`, `files` (paths, up to 10, 50 MB each; relative to the workspace) | `{id, agent}` |
| `leo_chat_ask` | `question`, `input` (below), `timeout_s` (optional, no default, max 3600), `wait_s` (optional, seconds this call blocks; see below); or `message_id` alone to resume | `{values, labels, text, timed_out, closed_reason?, message_id, pending?}` |
| `leo_chat_ask_withdraw` | `message_id` | `{message_id, withdrawn: true}` |
| `leo_chat_history` | `limit` (max 200), `before`, `task` | a page (below) |
| `leo_chat_schedule` | `text` (Markdown), `at` (RFC3339 with an offset) | `{id, at}` |
| `leo_chat_schedule_list` | none | your pending reminders, soonest first: `[{id, at, text}]` |
| `leo_chat_schedule_cancel` | `id` | `{id, cancelled: true}` |

A headless task run has `LEO_TASK` and `LEO_RUN_ID` set, so its posts become
`task` cards in the owner's thread. A `runtime: persistent` task runs in an
agent that serves every turn, so the daemon files that agent's posts and asks
under the task run whose turn is in flight.

To show a file, post it: `leo_chat_post` with `text` as the caption and `files`.
To ask about a file, post it first and then call `leo_chat_ask`: an ask carries
no files, and the thread keeps the two adjacent.

### Ask inputs

`input` is `{type, options?, allow_text?, min?, max?, placeholder?}`, one per ask:

| `type` | Answered by | Options |
|--------|-------------|---------|
| `buttons` | tapping a choice, which submits at once | 1–12, required |
| `radio` | selecting one choice, then submitting | 1–12, required |
| `checkboxes` | selecting `min`–`max` choices, then submitting | 1–12, required |
| `text` | one free-text field | forbidden |

`min` and `max` apply to `checkboxes` only: `min` defaults to 0 and `max`
defaults to the number of options. An ask is rejected when `min < 0`,
`max < 1`, `min > max` or `max` exceeds the option count, or when a nonzero `min`
or any `max` is set on another input type.

Bare-string options are accepted only as MCP tool input; on the wire (API
and events) options are always `{value, label}` objects, plus an optional
`description` (omitted when empty) on every input type. `allow_text` (choice
types) also accepts a free-text answer, `placeholder` hints the text field. Omitting
`input` and giving top-level `options` asks `buttons`; giving both is an error.

An answer is `{values, text}`:

- `buttons`/`radio`: exactly one known value, or, with `allow_text`, no value
  and non-empty `text`.
- `checkboxes`: known, distinct values, `min ≤ count ≤ max`; with `allow_text`,
  `text` may accompany the values or replace them (an empty selection is
  allowed only with `text`, even if `min > 0`). Without `allow_text`, an empty
  selection is a valid answer when `min` is 0.
- `text`: no values, non-empty `text`.
- `text` is at most 4000 characters, and refused on a choice type without
  `allow_text`.

The tool returns `values` with their `labels` (same order) and the `text`.
An ask that closed without an answer returns empty `values`, `timed_out: true`
and a `closed_reason`.

The `questions` input is not an `input` type an agent can ask for: the daemon
builds it for an `AskUserQuestion` (see [Questions cards](#questions-cards)).

### Ask lifecycle

An ask is `open` until it is answered, withdrawn, times out, or its agent is
gone. Asks from an agent have **no deadline** by default: omit `timeout_s` (or
pass `0`) and the question waits for as long as it takes. A positive
`timeout_s` (at most 3600) sets a deadline the daemon keeps, not the tool call:
the ask `expires` when it passes. An ask from a headless `runtime: oneshot` task
run, or from a persistent task whose owner is a different agent, has no agent
to hand a late answer to, so without `timeout_s` it keeps a 300-second deadline.

- **The call window.** One `leo_chat_ask` call waits at most 30 minutes, under
  Leo's 32-minute MCP tool ceiling. If the question is still open then, the
  call returns `pending: true` with its `message_id`, and calling
  `leo_chat_ask` again with only that `message_id` keeps waiting. The agent
  does not have to: a call the harness abandons leaves the ask open.
- **`wait_s`.** Bounds only how long one call blocks (clamped to the call
  window); it never sets or changes the ask's deadline. `wait_s: 0` posts the
  question and returns `pending: true` with the `message_id` immediately, so an
  open-ended question need not hold the agent's turn; the answer comes back as
  a late-answer message. With `timeout_s` too, the call blocks for the shorter
  of the two. Negative or non-integer values are rejected. Omitted, the call
  waits as before. It works the same when resuming by `message_id`.
- **Late answers.** When an ask is answered and no `leo_chat_ask` call is
  blocked on it, the daemon delivers the answer to the asking agent as an
  ordinary inbound chat message that replies to the ask, through the usual
  [delivery](#delivery) (a suspended agent resumes for it). The agent sees:

  ```
  [Leo Chat] Yes
  In reply to your leo_chat_ask 01JABC… (2026-10-15T18:00:00Z): Ship it?
  Answer: {"message_id":"01JABC…","values":["y"],"labels":["Yes"],"text":""}
  ```

  The first line is the chosen labels, then any free text (`(no selection)` if
  there is neither). A resume with the `message_id` still returns the stored
  answer, so an agent that both resumes and receives the delivery may see an
  answer twice. Asks from a task run are not delivered; resuming returns them.
- **Blocked answers are delivered too.** When a `leo_chat_ask` call *is*
  blocked on the ask, it returns the answer as its tool result, and the daemon
  also delivers the same message as above, so a call that gave up waiting
  still gets it. The delivered message carries a line before `Answer:`:

  ```
  Note: this answer was also returned as your leo_chat_ask result. If you already acted on it, do not act again. It does not override auto mode: an action auto mode denied is approved only from the approval card Leo Chat posts for it.
  ```

  One message is delivered however many calls were blocked. Its reply is not
  captured into the chat thread (the agent's "already handled" is noise).
  Withdrawn, timed-out and agent-gone asks are never delivered. Task-run asks
  get no user turn.

  **An answer does not unlock an action Claude Code's auto mode denied.**
  Claude Code labels every turn a plugin delivers as system-originated, even
  one sent as a user turn, and the classifier only trusts turns a person typed.
  An action auto mode denied is approved from its own card instead; see
  [Denied actions](#denied-actions).
- **Withdraw.** `leo_chat_ask_withdraw` closes your own open ask. It is
  refused for another agent's ask and conflicts when the ask is no longer open.
  A blocked call returns at once.
- **Closed reasons.** A timed-out, withdrawn, agent-gone or dismissed ask is
  `expired`, with `closed_reason` `timeout`, `withdrawn`, `agent_gone` or
  `dismissed` (the last only for a [questions card](#questions-cards)). Existing clients
  that read only `state` keep working.
- **Agent gone.** `leo agent stop` and removing an agent close its open asks as
  `agent_gone`. Idle suspension, a crash restart, a graceful restart and a
  daemon restart do not.
- **Restarts.** Open asks survive a daemon restart. One with a deadline gets it
  re-armed for the time left, or expires at once if the deadline passed while
  the daemon was down. A resume after a restart reads the store: the answer,
  or `pending: true` while the ask is open. A permission prompt is different:
  its hook dies with the daemon, so it expires.

### Reminders

`leo_chat_schedule` posts `text` into your thread at `at`, which must be an
RFC3339 time with an offset (`2026-10-14T09:00:00-04:00`), strictly in the
future and at most a year out; anything else is rejected. Replies give `at` in
the daemon's local offset.

- **Thread.** A reminder belongs to the thread it will post into: your own
  for an agent, the task owner's for a task run (resolved when you schedule).
  List and cancel see only that thread's reminders. Cancelling an unknown or
  another thread's id is an error, as is cancelling one that has already
  fired or been cancelled.
- **Firing.** It posts a normal outgoing `text` message, so it pushes. From a
  task run it posts as a `task` card carrying the scheduling run's `task` and
  `run_id`.
- **Restarts.** Reminders are stored in `chat.db`, and the daemon fires any that
  came due while it was down, once each. One more than a minute overdue ends
  with a line such as `_(late — scheduled for Tue 14 Oct 2026 09:00 EDT)_`
  (daemon local time).

Recurring and editable reminders are not supported: cancel and schedule again.

## Permission prompts

Supervised Claude agents get a `PermissionRequest` hook. When Claude asks
for permission, the prompt posts to the agent's thread as a `permission`
message with `allow` and `deny` buttons, and the hook waits up to
`chat.permission_timeout` for your answer. Claude's own terminal dialog stays
up meanwhile, so either side can answer:

- Answered in chat: the hook returns the decision and the dialog closes.
- Answered in the terminal: Claude ends the hook and runs or skips the tool;
  the message becomes `answered` with answer `{values: ["terminal"]}`.
- No answer in time: the hook returns no decision, the dialog stays, and the
  message becomes `expired`. Unlike an ask, a permission prompt always has this
  deadline, because a tool call is blocked on it.

Agents with `bypass_permissions` never ask.

## Denied actions

Claude Code's auto-mode classifier sometimes denies a tool call (a `git push`,
say). An answer in chat cannot unlock it (see [Ask lifecycle](#ask-lifecycle)), so Leo posts
a card for it instead and lets you approve that exact call.

1. **Card.** When a supervised Claude agent's call is denied, its
   `PermissionDenied` hook reports it and a `permission` message posts to the
   agent's thread with `permission.denied: true`, the classifier's `reason`,
   and `Approve` / `Deny` buttons (values `allow` / `deny`). The card shows the
   tool and its whole input, never clipped: `permission.summary` and the
   message `text` carry the canonical input (JSON with sorted keys; for `Bash`
   everything but the `description`, so `dangerouslyDisableSandbox`,
   `run_in_background` and `timeout` show too). A second denial of the same
   agent, tool and input while the card is open posts no second card. An
   unanswered card expires after 30 minutes. An input too large to show whole
   is never offered (the cap is 64 KiB, and numbers are matched as written: `5`
   and `5.0` are different calls).
2. **Approve.** Leo records a one-shot grant for that agent, tool and canonical
   input, then delivers `[Leo Chat] Approved: <tool> <input>. Run it again now,
   exactly as written.` as a user turn.
3. **Allow.** A `PreToolUse` hook (`leo dispatch preapprove`) asks the daemon
   whether a live grant matches the call. Matching is exact (byte-equal
   canonical input, no prefixes or globs), per agent, and the grant is spent
   by the check, so the call runs once. A match makes the hook print
   `permissionDecision: "allow"`; anything else (no grant, a different call,
   an error, a timeout) prints nothing and the classifier decides as usual.
   The hook never prints an allow in a dispatch.
4. **Deny** closes the card and delivers `[Leo Chat] Denied: <tool> <input>.`;
   no grant is made.

An approved card stays `answered` and gains `closed_reason`: `used` once the
grant is spent, `expired` when 30 minutes pass first, the daemon restarts
(grants live in memory only) or the agent launch it was made for ends, and
`revoked` when you later deny the same action. While a grant is live, a repeat
denial of the same call posts no new card: the retry just runs.

A card and its grant belong to one *launch* of the agent (the per-launch
attention token its hooks carry), not to its name. Renaming agents cannot move
a grant to another agent, and a relaunched agent does not inherit the old
launch's grants.

**Security.** A `PreToolUse` allow bypasses the classifier, `hard_deny`
included, so the grant is narrow: exact, one-shot, 30 minutes, one agent.
Only an operator-authenticated answer creates one: answering a denied-action
card on the daemon's unix socket (the route every local process of your user
reaches, an agent included) with no credentials is refused with `403`, as is an
agent token. Over TCP it needs the operator token (or a paired device's).

**Approving from the Mac app (socket).** The socket answer route also accepts
`Authorization: Bearer <token>`, checked exactly as on TCP: the operator
`api.token` or a paired device's token, which then counts as an operator
answer. A Bearer header that does not validate (unknown, revoked, an agent
token, malformed) gets `401`, never a quiet downgrade to an anonymous socket
answer; with no header nothing changes. Only this route reads the header; the
other socket routes keep trusting the socket. A client that reaches the daemon
only through the socket (locally, or an SSH `-L` forward of a remote daemon's
socket) pairs there too: the operator runs `leo pair --json` on the daemon's
host and the client redeems the `pairing_code` at `POST /api/v1/pair` on the
socket (`{"pairing_code", "device_name"}` → `{"device_id", "token"}`), keeps
the token in its Keychain, and sends it as the Bearer header. The code is the
credential and is rate-limited as on TCP. Revoke with `leo devices revoke <id>`;
the token stops working on the next request.

**Threat model.** All of this stops an agent from approving its own denial by
accident or in passing. It does not stop an agent that deliberately sets out to
do it. Agents run as your OS user, so an agent with a shell can read the
operator token from `~/.leo`, or run `leo pair` and redeem the code, and then
answer its own card. Closing that gap would need operator credentials agents
can't read, for example agents running as a separate OS user. The classifier
denial is the guard; the chat card is a convenience for lifting it, not an
isolation boundary.

**Switch.** `chat.approve_denied_actions` (default `true`). Off posts no cards
and honours no grants. The `PreToolUse` hook is installed when an agent
launches, and only with the switch on, so after changing it relaunch the
agent; an agent launched with it off shows cards if you turn it on later but
cannot run the approved call until it relaunches.

Each approved retry costs one daemon round trip before every tool call of an
agent launched with the switch on (the hook is bounded at 2 seconds and fails
closed).

## Questions cards

When a supervised Claude agent calls `AskUserQuestion`, the same
`PermissionRequest` hook posts ONE `ask` message for all of its questions
(up to 4) instead of the Allow/Deny prompt. It has no `permission` field, and
its `input` is of type `questions`:

```json
{"type":"questions","questions":[{"id":"q1","header":"Size","question":"Which size?","multi":false,"allow_text":true,"options":[{"value":"L","label":"L","description":"large"}]}]}
```

The daemon assigns ids `q1..qN` by position. `value` equals `label`, and
`allow_text` is always true (Claude always offers "Other"). Top-level `options`,
`min`, `max` and `placeholder` are absent. An `AskUserQuestion` that does not
fit (more than 4 questions, duplicate question text or labels, no options)
falls back to the ordinary Allow/Deny prompt.

Answer with `POST /api/v1/chat/{agent}/messages/{id}/answer`:

```json
{"answers":{"q1":{"values":["L"],"text":"…"}}}
```

Top-level `values` and `text` must be empty or absent, and `answers` is a 400
on any other input type. The answer is validated per question (400 on failure):

- every question id is present, and no unknown ids appear;
- each question has at least one value or non-blank text;
- single-select allows at most one value, and not a value together with text;
- multi-select values are distinct;
- every value is a known option;
- text is trimmed and at most 4000 characters.

The hook then answers Claude with `allow` and an `updatedInput` of the original
`questions` array, verbatim, plus `answers` keyed by exact question text: the
chosen label or the free text for a single-select question, and an array of the
chosen labels with any free text as its last element for a multi-select one.
The terminal dialog is skipped and Claude receives the answers.

The answered message has `state: "answered"` and `answer:
{"values":[],"text":"","answers":{…}}`. Answered in the terminal first: `answer:
{"values":["terminal"],"text":""}`, with no `answers`.

`POST /api/v1/chat/{agent}/messages/{id}/dismiss` (empty body) closes an open
card without answering it: `200` with the message, now `expired` with
`closed_reason: "dismissed"`. It is a `400` for a message that is not a
questions card and a `409` for a card already settled. A timeout is `expired`
with `closed_reason: "timeout"`.

In every case but an answer from chat (dismissal, timeout, daemon shutdown or
restart, the hook going away, an answer given in the terminal first) the hook
prints nothing, Claude's own dialog stands, and nothing is ever denied. The
timeout is `chat.question_timeout` (default and maximum `1h`), not
`chat.permission_timeout`. A settled
card is a `409`, and a late answer is never delivered to the agent as a reply:
the tool call is gone.

The `chat.updated` event is `change: "answer"` for an answer and
`change: "state"` for a dismissal or timeout. The observe hello lists the
`chat.questions` feature.

> The `PermissionRequest` hook output `updatedInput` is not in Claude's
> documented hook contract (verified against claude 2.1.303). The documented
> route for the same effect is a `PreToolUse` hook that returns
> `permissionDecision: "allow"` with the same `updatedInput`; switch to it if
> this path ever breaks.

## Task failure cards

When a `runtime: oneshot` task ends in failure (every attempt used, not
interrupted) and has `notify_on_fail: true`, the daemon posts a card into the
task owner's thread, whether or not the task has `channels`. Cron firings and
`leo run` both count. The card is a `task` message (`task`, `run_id` set) and
pushes like any other agent message:

```
**Task failed: <name>**
Run `<run_id>` · <n> attempt(s)
<first 500 characters of the error, in a code block>
Log: `<log path>`
```

The thread is the task's owner, resolved as for any task output, including the
fallback to `assistant` with a system note when the owner is not an agent. If
the task also has `channels`, the channel notification still fires; drop
`channels` at cutover to end the duplicate. Persistent tasks run inside their
agent and post no card, and interrupted runs post nothing. With the daemon
down or chat off, `leo run` prints a warning and the run's result is
unchanged.

## API

Every route takes the operator token or a paired-device token (agent and
API-client tokens are refused) and answers with the usual
`{ok, data, error?}` envelope. The daemon's unix socket serves the same paths
without a token for the Mac app.

| Route | Body | `data` |
|-------|------|--------|
| `GET /api/v1/chat/threads` | | `{threads: [Thread]}` |
| `GET /api/v1/chat/{agent}/messages?before=&limit=&task=` | | `{messages: [Message], has_more}`, newest first, `limit` ≤ 200 |
| `POST /api/v1/chat/{agent}/messages` | `{text, reply_to?, attachment_ids?}` | `Message` (`202`) |
| `POST /api/v1/chat/uploads` | multipart: one `file` part, optionally after an `agent` field; 50 MB | `Attachment` |
| `GET /api/v1/chat/attachments/{id}` | | the file, with `Range` support; `410` once pruned |
| `POST /api/v1/chat/{agent}/messages/{id}/answer` | `{values, text?}`, or `{answers}` for a [questions card](#questions-cards) | `Message`; `400` when the answer does not fit the message's `input`, `409` once settled |
| `POST /api/v1/chat/{agent}/messages/{id}/dismiss` | | `Message`, expired as `dismissed`; `400` unless a questions card, `409` once settled |
| `POST /api/v1/chat/{agent}/read` | `{up_to}` | |
| `GET /api/v1/chat/asks?state=open` | | `{messages: [Message]}`: every open `ask` and `permission` message on this host, all agents, oldest first; `400` unless `state=open` |
| `PUT /api/v1/agents/{name}/seen` | | `{agent, seen_at}`: the agent was just looked at |
| `PUT /api/v1/agents/seen` | `{agents: [name]}` (1 to 200) | `{agent: seen_at}` for each; one bad name rejects the batch with `400` |
| `GET /api/v1/agents/seen` | | `{agent: seen_at}` for every agent ever marked |

The socket serves the seen routes at the same `/api/v1/agents` paths, like the chat routes. `seen_at` is RFC 3339,
stamped with the daemon's clock and never moves backwards, so a stale write
returns the stamp already held. It is the per-agent "last looked at" the apps
share to decide which finished agents are unread (compare it with the agent's
`attention.at`); marking chat messages read stays with `/read`. Events can arrive out of order, so a client keeps the greatest `seen_at` it has seen per agent.

The agent tools use `POST /api/agent/{name}/chat/{post,ask,ask/withdraw,history}`
(agent token); `ask/withdraw` takes `{message_id}` and answers
`{message_id, withdrawn: true}`, with `400` for another agent's ask and `409`
for one that is no longer open.

The socket also serves `POST /chat/task-failure`
`{task, run_id, attempts, error, log_path}` → `{id, agent}`, which `leo run`
uses to report a failed run for a [failure card](#task-failure-cards). It is
never served on TCP.

An upload without an `agent` belongs to the first message that sends it.
Audio uploads make that message a `voice` note.

**Message:** `{id, agent, direction (in|out), kind (text|voice|file|task|ask|permission|system),
text, sender?, transcript?, reply_to?, task?, run_id?, state, answer?: {values, text, answers?}, input?: {type, options?, allow_text?, min?, max?, placeholder?, questions?}, permission?: {tool, summary, denied?, reason?},
attachments: [{id, filename, mime, bytes, available}], ts, deadline?, closed_reason?}`; `state` is always
present (empty on outbound text) and `attachments` is `[]` when there are none. States: inbound
`pending|delivered|failed`; `ask` and `permission` `open|answered|expired`. `deadline`
(RFC3339) is present only on an ask that has one; `closed_reason`
(`timeout|withdrawn|agent_gone|dismissed`) only on an `expired` ask, never on an ordinary permission prompt. An approved [denied-action card](#denied-actions) stays `answered` and carries `used` or `expired`.

`sender` is `client:<name>` on a message an [API client](api-clients.md) posted
(`can_post`), and absent on every message the agent wrote.

**Thread:** `{agent, last_message, unread, pinned}`. Only `assistant` is
pinned.

### Events

`GET /api/v1/events` (and the socket's `/events`) carries:

| Event | Payload beyond `seq`/`at` |
|-------|---------------------------|
| `chat.message` | `agent`, `message` |
| `chat.updated` | `agent`, `message` (with `closed_reason` once an ask closes), `change` (`transcript`, `state` or `answer`) |
| `agent_seen` | `agent`, `seen_at`: published for every seen write, with the stamp now held |

These three follow the REST chat and seen routes' access rule: only the operator token, a paired device or a trusted proxy's SSO identity receives them on `/api/v1/events`. A stream opened with the agent token never carries them (they hold other agents' asks and permission prompts), so its `seq` has gaps where they were; refetch the snapshot rather than replaying gaps, as for any dropped stream.

### Push

An agent's outbound messages (not permission prompts or system notes) push
as kind `chat`: title the agent, body the text or file names, plus
`message_id`, `message_kind`, `input_type` for an ask (always sent; omitted on
posts and permission prompts) and, for a `buttons` ask, `options` when they fit. A
permission prompt keeps the `needs_input` attention push as its only alert,
which carries the prompt's `message_id` with `message_kind: "permission"`.
A [questions card](#questions-cards) is the ordinary chat push (`message_kind:
"ask"`, `input_type: "questions"`, no `options`); the agent's own `needs_input`
alert for the same question is dropped in its favour. Both go through the per-state [push policy](config-reference.md#pairing-a-phone). While a Mac app [holds presence](presence.md), none of these push.

## Trust boundary

The agent routes name the caller in the path, and every agent shares one
agent token, so an agent could post into another agent's thread by lying
about its name. The tools keep honest agents in their own thread; they are
not a security boundary between agents.
