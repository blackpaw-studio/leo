# Turn snapshots

Leo records what each turn of a supervised agent changes in its git workspace. For the last 10 turns an app can show the diff, undo the newest turn, and redo that undo until the agent's next turn starts.

Undo and redo change **files only**. They never move `HEAD`, rewrite commits or touch your index, so an undone turn shows up as uncommitted changes.

## What is covered

Supervised agents on `claude`, `codex` and `opencode` whose workspace is a git work tree with at least one commit. Snapshots hold tracked and untracked files, not ignored ones. Dispatches have no turns of their own here.

Otherwise the list answers `supported: false` with a `reason`:

| Reason | Meaning |
|---|---|
| `not_git` | The workspace is not in a git work tree. |
| `no_commits` | The repository has no commit yet. |
| `harness` | The harness doesn't report turn hooks (pi, agy). |
| `disabled` | `turn_snapshots` is `false`. |

Turns are recorded from the hooks agents send to the web listener, so nothing is recorded with `web.enabled: false`.

## Turning it off

On by default. Set it for everything, or per template:

```yaml
defaults:
  turn_snapshots: false
templates:
  coding:
    turn_snapshots: true
```

A change applies from the agent's next turn. Turns already recorded stay in the repository.

## Where it is stored

In the workspace repository's own refs, and nowhere else:

```
refs/leo/turns/<agent>/<seq>/base      the work tree when the turn started
refs/leo/turns/<agent>/<seq>/end       the work tree when it ended
refs/leo/turns/<agent>/<seq>/preundo   the work tree just before an undo; present while undone
refs/leo/turns/<agent>/<seq>/restoring  present while an undo or redo writes files, and after one was interrupted
refs/leo/turns/<agent>/<seq>/lost      marks a turn whose end was never recorded
```

Each is a commit on top of `HEAD` at the time, with JSON metadata as its message. Older turns are pruned as new ones end. An agent that is renamed starts over under its new name.

Because they are refs in your repository:

- `git log --all` and graph clients show them.
- `git push --mirror` publishes them, prompt previews and untracked files included. An ordinary `git push` doesn't.
- Large untracked files are written to the object store each time they change. Ignore them, or turn snapshots off for that agent.

To remove an agent's turns:

```bash
git for-each-ref --format='delete %(refname)' refs/leo/turns/<agent>/ | git update-ref --stdin
```

## Routes

On the web API and, with the same paths, on the daemon's Unix socket.

| Route | Answer |
|---|---|
| `GET /api/v1/agents/{name}/turns` | `{supported, reason?, root?, turns}`, newest first |
| `GET /api/v1/agents/{name}/turns/{seq}/diff` | `{seq, baseline_commit, end_commit, files, truncated}` |
| `POST /api/v1/agents/{name}/turns/{seq}/undo` | `{turn}` |
| `POST /api/v1/agents/{name}/turns/{seq}/redo` | `{turn}` |

`root` is the work tree's absolute path; every path is relative to it. A turn:

```json
{
  "seq": 7,
  "prompt_preview": "add a retry to the uploader",
  "started_at": "2026-12-21T10:00:00Z",
  "ended_at": "2026-12-21T10:04:12Z",
  "outcome": "completed",
  "baseline": "prompt",
  "files_changed": 2,
  "additions": 31,
  "deletions": 4,
  "undoable": true,
  "undone": false,
  "redoable": false,
  "shared": false,
  "baseline_commit": "<full object id>",
  "end_commit": "<full object id>"
}
```

- **`outcome`:** `completed`, `interrupted`, `failed`, or `running`. A running turn has no `ended_at` or `end_commit`, and its counts are zero.
- **`baseline`:** `prompt` when the turn's start was recorded as it began. `previous_end` when that took over 2 seconds or failed, and the last turn's end stands in: edits made between the two turns then count as this turn's. After three starts in a row ran out of time in one repository, the next ones don't wait for it, and Leo tries again every 10 minutes.
- **Dropped turns:** when neither a turn's end nor the next turn's start could be recorded in time, the first turn leaves the list, since its changes can't be told from the next one's.
- **`shared`:** another agent, or a dispatch not isolated in a worktree, worked in the same work tree during the turn. Its changes are in this turn's diff too. Also `true` when the daemon restarted during the turn and can't know.
- **`baseline_commit`, `end_commit`:** readable with git from any worktree of the repository while the turn is kept.

Each of a diff's `files` has `path`, `old_path` (renames), `status` (`added`, `modified`, `deleted`, `renamed`, `type_changed`), `old_mode`, `new_mode`, `additions`, `deletions`, `binary`, `patch` and `truncated`. A patch is cut at 1 MiB, and all of them together at 8 MiB; `truncated` marks the files that were.

The event stream sends `agent_turns_changed {agent}` when a turn starts, ends, is undone, is redone or is dropped, once the change can be read back. The capability is `turn_snapshots`, in the hello's `features`.

### Errors

The usual `{ok: false, error, code}` envelope, with details under `data`.

| Status | Code | When |
|---|---|---|
| `404` | `not_found` | Unknown agent or turn. |
| `409` | `running` | Diff of a turn that hasn't ended. |
| `409` | `not_undoable` | Not the newest turn still in place, still running, or see [Limits](#limits). |
| `409` | `not_redoable` | Not the latest undo, or a new turn has started since. |
| `409` | `drifted` | Files changed since: `data.paths`. Nothing was touched. |
| `422` | `unsupported` | No snapshots for this agent: `data.reason`. The list answers `200` instead. |
| `500` | `partial` | The restore failed midway; `data.paths` are not restored. Redo puts everything back. |
| `503` | | The daemon runs without the service. |

### Auth

The `GET` routes take the operator token, a paired device's token, or a trusted proxy's SSO identity. Undo and redo take the token alone. Agent tokens are refused on all four.

## When undo refuses

Undo only runs when every file the turn changed is still exactly as the turn left it. It answers `drifted`, and touches nothing, when one of them:

- was edited, deleted or recreated since
- has a staged change made after the turn
- is ignored now, or otherwise hidden from git
- would replace a directory, file or symlink the turn didn't create

Undo never deletes a file your ignore rules cover: it may have been there before the turn, which only brought it into view by editing `.gitignore` or with `git add -f`.

## Limits

- Only the newest turn can be undone. Undos stack: after undoing turn 7, turn 6 is next.
- Commits in submodules and nested repositories show up in diffs but are never undone. A turn that deletes a nested repository, or its `.git`, can't be undone at all.
- Nor can a turn that touches paths its start snapshot couldn't read, such as an unreadable directory or a nested repository without commits.
- Commands from the repository's own config don't run. A turn that touches files behind a `filter.*` driver defined there can't be undone; drivers from your global config, such as Git LFS, work as usual.
- A redo can leave a file in place that it should delete: one that is tracked but matches an ignore rule, deleted by the turn and restored by the undo. The redo still answers `200`, and a later undo of the turn answers `drifted`. Delete the file by hand to finish the redo.
- Git keeps only the executable bit of a file's mode, so a restored file gets default permissions.
