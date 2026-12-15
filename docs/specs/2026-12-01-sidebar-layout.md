# Sidebar Layout API

**Status:** shipped with the `sidebar_layout` feature · **Clients:** Leo.app (Mac), Leo iOS

A daemon stores one sidebar layout for its own agents: named **sections**, each with a
display **density** and an ordered list of agent names. Apps group a machine's agents by
it instead of keeping a local Pinned list. Per-device state (collapsed sections,
dismissed suggestions) stays on the device.

## Routes

| Where | Routes | Auth |
|---|---|---|
| Socket | `GET`/`PUT /sidebar/layout` | the 0600 socket |
| Web | `GET /api/v1/sidebar/layout` | operator token, paired device, or a trusted proxy's SSO identity |
| Web | `PUT /api/v1/sidebar/layout` | operator token or paired device token |

Both servers run the same handlers, so they answer with the same bytes. A daemon that
predates the feature answers 404; clients also gate on the `sidebar_layout` hello feature.
With the store unavailable (its file would not open at boot) the routes answer 503.

### `GET`

```json
{"ok":true,"data":{"rev":7,"sections":[
  {"id":"5C1E…-UUID","name":"Assistants","density":"tiles","agents":["home","health"],"hide_stopped":false},
  {"id":"9A0B…-UUID","name":"Pinned","density":"rows","agents":["leo-app"],"hide_stopped":false}]}}
```

Every section carries `"hide_stopped"` (boolean, always emitted, `false` included): when
true the apps leave stopped agents out of it. A PUT that omits it keeps the stored value of
the section with the same id (`false` for a new id); `true`/`false` set it explicitly. Its
presence in a section tells a client the daemon supports it; the `sidebar_hide_stopped`
hello feature says the same up front. Older daemons reject the unknown field.

A daemon that never stored a layout returns `{"rev":0,"sections":[]}`. `agents` is always
an array.

### `PUT` `{"base_rev": <int>, "sections": [...]}`

Replaces the whole layout. Both keys are required.

- **200** `{"ok":true,"data":{"rev":8,"sections":[…]}}`: the layout as stored (names trimmed).
- **409** `{"ok":false,"code":"conflict","error":"stale base_rev","data":{"rev":9,"sections":[…]}}`:
  `base_rev` is not the stored revision; `data` is the current layout. Apply the same
  operation to it and retry.
- **400** `{"ok":false,"code":"invalid_layout","error":"<message>"}` for:
  - an empty or non-UUID `id`, or two sections with the same `id` (case-insensitive);
  - a name outside 1–40 characters once trimmed;
  - a `density` other than `rows` or `tiles`;
  - an empty agent name, or an agent in two places;
  - more than 20 sections, or more than 200 agents in total;
  - unknown fields, a missing or negative `base_rev`, a missing `sections`, malformed
    JSON, or a body over 64 KiB.

Agent names are not checked against existing agents: one can be deleted while a PUT is in
flight, and clients ignore names they do not know.

## Revisions

`rev` is 0 until the first write and grows by exactly 1 with every stored change: a PUT,
a prune, a rename. The first PUT against the empty layout sends `base_rev: 0` and stores
`rev: 1`.

- **Agent deleted:** it is removed from its section. An agent in no section changes
  nothing, bumps nothing and publishes nothing.
- **Agent renamed:** its entry is renamed in place, so it keeps its section and position.
  A stale entry already under the new name is dropped so no agent is in two sections.
- **Agent moved to another machine:** the source's delete prunes it; it lands in no
  section on the destination.

## Change stream

`sidebar_layout_changed` on `/api/v1/events` and the socket event stream, after every
stored change:

```
event: sidebar_layout_changed
data: {"seq":1234,"at":"2026-12-01T…Z","rev":8,"sections":[…]}
```

The payload is the whole layout. Drop an event whose `rev` is not greater than yours. The
event is operator-class only (withheld from the agent token).

## Storage

`<home>/state/sidebar_layout.json` holds `{rev, sections}`. Writes are atomic (temp file,
fsync, rename, mode 0600) and serialized under one mutex; the event is published under
the same lock, so events leave in revision order. A file that cannot be parsed fails the
open (the feature is off, with a warning in the log) rather than being overwritten.
