# Plan: Mac presence holds iOS push (daemon half)

Spec (source of truth; it wins if this plan disagrees): `/Users/evan/.leo/agents/leoterm/docs/specs/2026-12-13-mac-presence-notifications.md`, section "Daemon". Repo `/Users/evan/.leo/agents/leo`, branch `feat/mac-presence`.

## Design summary
- `internal/presence`: an in-memory store mapping `client_id → {platform, expires_at}`. The clock is injected, there are no globals, and nothing is persisted, so a restart clears it.
- `internal/service/process.go` builds one store and injects it into three consumers:
  - the daemon socket server, via `daemon.WithPresence`
  - the web server, via `StartWeb` → `web.New` (same path as `machineStats`)
  - the Notifier, via `push.WithPresenceHold(store.Active)`
- The Notifier gate sits in `enqueue`, the single choke point for every send. That also covers held permission alerts that are released after presence starts. The tracking maps (`last`, `previews`, `openPermissions`, `openQuestions`) keep updating while presence is live, so state stays correct after presence ends.
- Capability `presence` is advertised in `observe.Features()`, which reaches both the hello and the `GET /api/v1/version` capabilities.

## Resolved decisions (orchestrator, 2026-12-13)
1. The gate goes in `enqueue`, not literally next to `n.allow`. Behavior is the same except that late-released held alerts are also dropped.
2. A missing or zero `ttl_s` returns 400. There is no implicit default; the Mac always sends one.
3. Live entries are capped at 64. A new id past the cap gets 429 `ErrTooMany`, but refreshing an existing id always succeeds.
4. The status surface is `GET /api/v1/presence` (socket and web) plus a `leo status` line and a JSON field.
5. Only platform `"mac"` is accepted. Any future platform needs a code change.
6. Each dropped alert logs one line, `push held: presence live (<agent>, <kind>)`, through the logger `wirePush` already builds (adds `push.WithLogger` if one is missing).

## Steps

**1. Store** (`internal/presence/store.go` and `store_test.go`)
- API: `New(opts...)`, `WithClock(func() time.Time)`, `Put(clientID, platform string, ttl time.Duration) error`, `Delete(id)`, `Active() bool`, `List() []Entry`.
- `Entry` is `{client_id, platform, expires_at}`. Expired entries are pruned lazily, and a mutex guards the map.
- Validation:
  - `client_id` must match `^[A-Za-z0-9._-]{1,128}$`.
  - `platform` must be `"mac"`.
  - TTL is clamped to `[30s, 600s]`.
  - Live entries are capped at 64.
  - Errors are typed.
- Tests first, using a fake clock and no sleeps:
  - Put makes `Active` true, and advancing past the TTL makes it false.
  - A refresh extends the expiry.
  - Delete is idempotent.
  - TTL is clamped at both ends.
  - A bad id or platform is rejected.
  - The cap holds while refreshes still pass.
- Verify: `go test -race ./internal/presence/`

**2. HTTP handlers** (`internal/presence/http.go` and `http_test.go`)
- Handlers: `PutHandler`, `DeleteHandler` (`r.PathValue("client_id")`), `ListHandler`.
- Request body: `{client_id, platform, ttl_s}`, read with `MaxBytesReader` at 4 KiB and decoded with `DisallowUnknownFields`.
- Responses: 204 on success, 400 for invalid input, 429 for too many clients. Errors use the shared `{error, code}` envelope.
- Tests via httptest, one per status.

**3. Notifier gate** (`internal/push/notifier.go` and `notifier_test.go`)
- Add `WithPresenceHold(func() bool)`. In `enqueue`, return early and log while the hold is true. Dropped alerts are never queued.
- Tests use the fake sender. While held, nothing is sent for any of these:
  - a needs_input transition
  - an outbound chat message
  - a held permission alert that gets released
- Once the hold ends, the next transition is sent.
- A questions card received while held still suppresses the later needs_input once the hold ends.
- Verify: `go test -race ./internal/push/`

**4. Service wiring** (`internal/service/push.go`, `process.go`)
- `wirePush` takes `hold func() bool`.
- Build the store before `daemon.New` (around :1099).
- Pass it to `daemon.WithPresence`, and pass `store.Active` to `wirePush` (:1310).
- This is wiring only, so no unit test is needed beyond any existing `wirePush` test.

**5. Socket routes** (`internal/daemon/handlers_presence.go`, `server.go`, plus a test)
- Mount `PUT /api/v1/presence`, `DELETE /api/v1/presence/{client_id}` and `GET /api/v1/presence` on the socket mux next to the chat and seen routes (around :444).
- They are served directly, so they work with web disabled.
- A nil store returns 503.
- Test: a PUT followed by a GET lists the entry.

**6. Web routes** (`internal/web/web.go` near :799, `WithPresence`, plus tests)
- Wrap all three routes in `requireOperatorToken`, as for `/api/v1/version`: operator and device tokens are allowed, the agent token is refused.
- Tests:
  - the agent token is refused
  - a device token gets 204
  - no token gets 401
  - GET lists the live entries
- Verify: `go test -race ./internal/web/ -run Presence`

**7. Feature flag** (`internal/observe/event.go`; expected lists in `httpapi/httpapi_test.go:126` and `clamp_test.go:69`)
- Add `FeaturePresence = "presence"`.
- Update the expected lists first, so the tests fail before the flag is added.

**8. `leo status`** (`internal/cli/status.go` and `status_test.go`)
- When the daemon is up, fetch socket `GET /api/v1/presence`.
- Text output: `Presence: 1 client (mac, expires in 2m10s) — iOS push held`, or `none`.
- JSON gets a `presence` field. If the fetch fails, omit the field; the status must not fail.
- Test with a stubbed fetch, and run it with `env -u TMUX`.

## Docs
- New `docs/configuration/presence.md` covering:
  - the routes, with examples
  - validation limits and status codes
  - auth
  - in-memory semantics
  - interaction with the `push.*` policy
  - the feature flag
  - debugging with `leo status`
- Link it from `docs/configuration/index.md`. Add one-line cross-references in the push section of `config-reference.md` and in `chat.md`.

## Integration gate
- Run `make test` and `make lint`. Check the load average first.
- If e2e covers `leo status` output, run `env -i HOME=$HOME PATH=$PATH TMUX_TMPDIR=$(mktemp -d) make e2e`. Otherwise note in the PR that it was skipped.
- Live check on an isolated test daemon: use a separate `LEO_HOME` and never run `leo service restart`. PUT presence, confirm no relay send for needs-input, DELETE, confirm the next one is sent.
- Review: `review.security`, because the change adds new auth'd routes that take untrusted input.
