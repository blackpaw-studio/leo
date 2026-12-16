# Per-template delegation profile

Status: draft (2026-12-15)

## Goal

A template can name a delegation profile. An agent spawned from that template routes its
`leo_dispatch(role: …)` calls through that profile, and so does every dispatch nested under it
at any depth, whatever template each nested dispatch runs on. `delegation.active_profile` stays
the default for everything else.

## Config

```yaml
delegation:
  active_profile: default          # global default, unchanged meaning
  profiles:
    default: { … }
    codex-heavy:
      implement: codex-implementer
      review: codex-reviewer

templates:
  rocket:
    delegation_profile: codex-heavy   # new, optional
```

- `templates.<t>.delegation_profile`: optional string naming a key of `delegation.profiles`.
  Empty or absent means the global default.
- **Partial profiles fall back.** If the effective profile doesn't map a role, the role resolves
  through `active_profile`. Validation still requires `active_profile` to map every declared role,
  as it does today. A template profile can map any subset.

## Effective profile resolution

For a dispatch request, in order:

1. **Nested dispatch** (`ParentDispatchID` set): the profile recorded on the parent dispatch
   record. If the parent is unknown, fail closed, the same way the read-only guard does.
2. **Top-level caller is an agent**: that agent's template's `delegation_profile`, read live from
   config at dispatch time.
3. **Otherwise** (oneshot `task:<name>` callers, agents with no template or a template with no
   profile): `active_profile`.

The resolved profile name is recorded on the dispatch record. Children inherit it from the
record, so a tree stays on one profile even if config changes mid-run, and the tree survives a
daemon restart. An explicit `template:` dispatch (the escape hatch) still records the inherited
profile, so its children keep it.

Role resolution becomes `ResolveRole(profile, role)`: look up the role in `profile`, then in
`active_profile`. Every caller uses the effective profile: the dispatch handler, the
`ExpectTemplate` guard, and the read-only guard (`isReadOnlyRoleTemplate` and the two internal
`ResolveRole` calls).

## Surfaces that reflect the effective profile

- **Role list injected into the agent** (`LeoNudge` / `DelegationBlock`, and the bridged
  `DelegationSection`) is rendered for the agent's template profile. The visible roles are the
  union of the template profile and `active_profile` (in practice the declared roles). The block
  stays routing-free, as today.
- **`leo_delegation` and `/api/delegation/resolve`** accept the caller (`from` or dispatch id) and
  report routing under the effective profile. They name the profile and mark which roles fell
  back to the default. With no caller they behave as today.
- **`leo delegation show/resolve`** CLI: add `--template <t>` to show or resolve under that
  template's profile.
- **Web UI / config API**: the template form gets a `delegation_profile` select fed by profile
  names (empty means "global default"). The config API round-trips the field.

## Validation and lifecycle

- An unknown profile name on a template is a validation error, except under the follow-lead
  invalid-entry carve-out, which treats it like other invalid lead references (logged and
  skipped, falling back to the default).
- Renaming a profile rewrites the template references that point at it (`config/rename.go`).
- Deleting a profile that a template references is refused, with the template names in the error.
- Changing a template's profile applies to new top-level dispatches immediately. Running trees
  keep their recorded profile. A running unbridged agent's injected role list refreshes on
  relaunch. Bridged agents pick it up through the existing poll.

## Out of scope

- A `delegation_profile` on oneshot tasks. They use the default. Persistent tasks already inherit
  through their owner agent's template.
- Cross-host behavior. The profile resolves on the daemon that handles the dispatch.
  `agent@host` and `target_agent` get no cross-host profile propagation.
- Per-profile `hide_native_agents`.
- Changing what `delegation.enabled` means. It stays global.

## Testing

- Resolution order: nested inherits parent record, top-level uses template, fallback to default,
  oneshot task uses default, unknown parent fails closed.
- Partial profile: an unmapped role resolves via `active_profile`.
- An explicit-template dispatch passes the inherited profile to its children.
- Read-only guard evaluates against the effective profile (a read-only role mapped differently in
  the template profile is still recognized).
- Validation: unknown profile errors, rename rewrites refs, delete refused while referenced,
  follow-lead carve-out.
- `leo_delegation` with a caller reports the template profile and fallback markers.
- Restart: a nested dispatch started after the daemon restarts still inherits from the persisted
  parent record.
