# Mac presence

When Leo's Mac app is open and you are at the keyboard, it shows alerts itself, so the daemon stops pushing to your phone. The Mac tells each daemon it is present with a short heartbeat; while any heartbeat is unexpired the daemon **drops** attention and chat pushes instead of sending them. There is nothing to configure in `leo.yaml`.

Dropped alerts are not queued. When presence ends, the phone is not sent what it missed; the next transition pushes as usual.

## How a client claims presence

The Mac sends `PUT /api/v1/presence` every 60 s while it is present, and `DELETE` when it stops being present (idle, locked, notifications off, quit). If it crashes or loses the network, the claim simply expires.

```bash
# Claim presence for 150 s
curl -X PUT -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"client_id":"3f0c1c1e-…","platform":"mac","ttl_s":150}' \
  http://localhost:8370/api/v1/presence          # 204

# List the live claims
curl -H "Authorization: Bearer $TOKEN" http://localhost:8370/api/v1/presence
# {"ok":true,"data":[{"client_id":"3f0c1c1e-…","platform":"mac","expires_at":"2026-12-13T12:02:30Z"}]}

# Release it (idempotent)
curl -X DELETE -H "Authorization: Bearer $TOKEN" http://localhost:8370/api/v1/presence/3f0c1c1e-…   # 204
```

The same three routes are served on the daemon's Unix socket, so they work with the web listener off.

| Route | Success | Notes |
|---|---|---|
| `PUT /api/v1/presence` | `204` | Creates or refreshes the claim; each PUT restarts the TTL. |
| `DELETE /api/v1/presence/{client_id}` | `204` | Idempotent: `204` whether or not the claim existed. |
| `GET /api/v1/presence` | `200` | `{ok, data: [{client_id, platform, expires_at}]}`, live claims only, sorted by `client_id`. |

## Limits and errors

| Rule | Detail |
|---|---|
| `client_id` | 1–128 characters of `A-Za-z0-9._-`. |
| `platform` | Only `"mac"`. |
| `ttl_s` | Required and positive; a missing or zero value is a `400`. Clamped to 30–600 s. |
| Body | At most 4 KiB, strict JSON: unknown fields and trailing data are rejected. |
| Live claims | At most 64. A new `client_id` past that is refused; refreshing an existing one always works. |

Errors use the usual `{ok:false, error, code}` envelope: `400 invalid_request`, `429 too_many_clients`, `503 presence_unavailable` (no store wired).

## Auth

On the web API the routes take the operator token or a paired device's token (the Mac app is one); the agent token is refused with `403`, and a missing token gets `401`. On the socket the 0600 file permissions are the auth, as for every socket route.

## Semantics

- **In memory only.** A daemon restart clears every claim; the Mac's next heartbeat (within 60 s) restores it. Until then pushes flow normally.
- **Per host.** Each daemon keeps its own claims. A Mac connected to two hosts heartbeats both; a host it is not connected to keeps pushing.
- **Held pushes.** The hold applies to every push the daemon would send: attention transitions, chat messages and asks, and permission alerts released after presence began. The per-state [`push` policy](config-reference.md#pairing-a-phone) still applies when no claim is live; presence does not change it.
- **Tracking continues.** The daemon keeps following each agent's state during presence, so what pushes once presence ends is exactly what would have pushed anyway.

## Feature flag

The daemon advertises `presence` in the `features` list of the `/api/v1/events` hello and in the capabilities of `GET /api/v1/version`. A client should check it before sending heartbeats to an older daemon.

## Debugging: "why didn't my phone buzz?"

`leo status` shows the live claims:

```
Presence:   1 client (mac, expires in 2m10s) — iOS push held
```

`none` means pushes are not being held. `leo status --json` carries a `presence` object (`held`, and `clients` with `client_id`, `platform`, `expires_in_s`); the field is omitted when the daemon is down or cannot be asked. Each dropped alert also logs one line to the daemon log: `push held: presence live (<agent>, <kind>)`.
