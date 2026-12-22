package turns

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

var (
	// ErrNotUndoable reports a turn that isn't the newest one in place, hasn't
	// ended, or touches files whose snapshots can't be written back.
	ErrNotUndoable = errors.New("the turn can't be undone")
	// ErrNotRedoable reports a turn whose undo isn't the most recent, or that
	// a later turn has expired.
	ErrNotRedoable = errors.New("the undo can't be redone")
)

// DriftError reports paths that changed since the turn; nothing was touched.
type DriftError struct{ Paths []string }

func (e *DriftError) Error() string {
	return fmt.Sprintf("%d of the turn's files changed since", len(e.Paths))
}

// PartialError reports a restore that failed midway, with the paths it didn't
// get to. The preundo snapshot is kept, so a redo can put everything back.
type PartialError struct {
	Paths []string
	Err   error
}

func (e *PartialError) Error() string {
	return fmt.Sprintf("%d files not restored: %v", len(e.Paths), e.Err)
}

func (e *PartialError) Unwrap() error { return e.Err }

// preundoMeta is the preundo commit's message.
type preundoMeta struct {
	V     int    `json:"v"`
	Seq   int    `json:"seq"`
	Agent string `json:"agent"`
	Root  string `json:"root"`
}

// Undo puts the files turn seq changed back to how they were at its start. It
// refuses with a *DriftError when any of them changed since the turn. HEAD,
// commits and the user's index stay as they are.
func (s *Service) Undo(ctx context.Context, agent string, seq int) (Turn, error) {
	return s.restore(ctx, agent, seq, true)
}

// Redo takes back the undo of turn seq.
func (s *Service) Redo(ctx context.Context, agent string, seq int) (Turn, error) {
	return s.restore(ctx, agent, seq, false)
}

func (s *Service) restore(ctx context.Context, agent string, seq int, undo bool) (Turn, error) {
	// A caller that hangs up must not leave the restore half done.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), operationTimeout)
	defer cancel()
	info, err := s.supported(agent)
	if err != nil {
		return Turn{}, err
	}
	runner := unhurried{s.Runner} // the operation's own limit is enough
	at, err := toplevel(ctx, runner, info.Workspace)
	if err != nil {
		return Turn{}, err
	}
	unlock, err := s.lockRoot(ctx, at)
	if err != nil {
		return Turn{}, fmt.Errorf("waiting for the work tree: %w", err)
	}
	defer unlock()
	r, err := openRepo(ctx, runner, info.Workspace, s.Logf)
	if err != nil {
		return Turn{}, err
	}
	if r.root != at {
		return Turn{}, errors.New("the agent's workspace moved")
	}
	h, err := r.load(ctx, agent)
	if err != nil {
		return Turn{}, err
	}
	rec, ok := h.find(seq)
	if !ok {
		return Turn{}, fmt.Errorf("turn %d: %w", seq, ErrNotFound)
	}
	if undo && undoableSeq(h.turns) != seq {
		return Turn{}, ErrNotUndoable
	}
	if !undo && (redoableSeq(h.turns) != seq || rec.end == nil) {
		return Turn{}, ErrNotRedoable
	}
	if writable, err := r.writable(ctx, rec); err != nil {
		return Turn{}, err
	} else if !writable {
		if undo {
			return Turn{}, ErrNotUndoable
		}
		return Turn{}, ErrNotRedoable
	}
	workspace, err := within(r.root, info.Workspace)
	if err != nil {
		return Turn{}, err
	}
	err = r.restoreTurn(ctx, agent, rec, undo, workspace)
	var partial *PartialError
	if err == nil || errors.As(err, &partial) {
		s.publish(agent)
	}
	if err != nil {
		return Turn{}, err
	}
	if h, err = r.load(ctx, agent); err != nil {
		return Turn{}, err
	}
	if rec, ok = h.find(seq); !ok {
		return Turn{}, fmt.Errorf("turn %d: %w", seq, ErrNotFound)
	}
	return s.describe(ctx, r, agent, h, rec)
}

// restoreTurn runs one undo or redo. Callers hold the work tree's lock.
func (r *repo) restoreTurn(ctx context.Context, agent string, rec record, undo bool, workspace string) error {
	filesCtx := ctx
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		filesCtx, cancel = context.WithDeadline(ctx, deadline.Add(-checkReserve))
		defer cancel()
	}
	release, err := r.quarantine(filesCtx)
	if err != nil {
		return err
	}
	defer release()
	snap, err := r.snapshotTree(filesCtx)
	if err != nil {
		return err
	}
	req := restoreRequest{base: rec.base.tree, end: rec.end.tree, current: snap.tree, workspace: workspace}
	if undo {
		req.expected, req.target = rec.end.tree, rec.base.tree
	} else {
		req.expected, req.target, req.resume = rec.base.tree, rec.preundo.tree, true
		req.interrupted = rec.restoring
	}
	root, err := os.OpenRoot(r.root)
	if err != nil {
		return fmt.Errorf("opening the work tree: %w", err)
	}
	defer func() { _ = root.Close() }()
	plan, drifted, err := r.planRestore(filesCtx, root, req)
	if err != nil {
		return err
	}
	if len(drifted) > 0 {
		return &DriftError{Paths: drifted}
	}
	// The refs that mark the turn undone and the restore begun are written
	// only once nothing stands against it, and before the first file changes.
	started, finished, err := r.restoreRefs(filesCtx, agent, rec, undo, snap.tree)
	if err != nil {
		return err
	}
	err = r.apply(filesCtx, root, plan, func() error {
		if undo {
			if err := r.keepObjects(); err != nil {
				return err
			}
		}
		return r.updateRefs(filesCtx, started...)
	})
	var stopped *interruptedError
	if errors.As(err, &stopped) {
		return r.partial(ctx, root, plan, stopped.err)
	}
	if err != nil {
		return err
	}
	if err := r.updateRefs(ctx, finished...); err != nil {
		if !undo {
			return err // still undone, so it can be redone again
		}
		r.logf("turns: turn %d of %q is undone, but still marked as being restored: %v", rec.seq, agent, err)
	}
	return nil
}

// restoreRefs are the ref updates before and after a restore's file changes.
// Current is what an undo finds in the work tree.
func (r *repo) restoreRefs(ctx context.Context, agent string, rec record, undo bool, current string) (started, finished []refUpdate, err error) {
	finished = []refUpdate{deleteRef(agent, rec.seq, refRestoring)}
	if !undo {
		if !rec.restoring {
			started = []refUpdate{createRef(agent, rec.seq, refRestoring, rec.preundo.commit)}
		}
		return started, append(finished, deleteRef(agent, rec.seq, refPreundo)), nil
	}
	commit, err := r.commitMeta(ctx, current, preundoMeta{V: metaVersion, Seq: rec.seq, Agent: agent, Root: r.root})
	if err != nil {
		return nil, nil, err
	}
	return []refUpdate{createRef(agent, rec.seq, refPreundo, commit), createRef(agent, rec.seq, refRestoring, commit)}, finished, nil
}

// within is dir relative to root, slash-separated.
func within(root, dir string) (string, error) {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("resolving workspace: %w", err)
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil {
		return "", fmt.Errorf("resolving workspace: %w", err)
	}
	return filepath.ToSlash(rel), nil
}

// writable reports whether a turn's snapshots can be written back.
func (r *repo) writable(ctx context.Context, rec record) (bool, error) {
	changes, err := r.treeDiff(ctx, rec.base.tree, rec.end.tree)
	if err != nil || len(changes) == 0 {
		return err == nil, err
	}
	var paths []string
	for p, c := range changes {
		// The files of a nested repo aren't in its snapshot. Once it is gone
		// they are lost, or look like files the turn added.
		if c.from.mode == modeGitlink && c.to.mode != modeGitlink {
			return false, nil
		}
		// The base says nothing about a file it is missing.
		if isMissing(p, rec.baseMeta.Missing) {
			return false, nil
		}
		if c.from.mode != modeGitlink && c.to.mode != modeGitlink {
			paths = append(paths, p)
		}
	}
	if len(r.blanked) == 0 || len(paths) == 0 {
		return true, nil
	}
	return r.unfiltered(ctx, paths)
}

// unfiltered reports whether none of paths is behind a filter the repository
// defines: that filter is off here, so a snapshot may hold either form of the
// file.
func (r *repo) unfiltered(ctx context.Context, paths []string) (bool, error) {
	if slices.ContainsFunc(paths, func(p string) bool { return path.Base(p) == ".gitattributes" }) {
		return false, nil // which paths were filtered is itself what changed
	}
	out, err := r.git(ctx, nulList(paths), "check-attr", "-z", "--stdin", "filter")
	if err != nil {
		return false, err
	}
	fields := strings.Split(string(out), "\x00") // path, "filter", driver
	for i := 2; i < len(fields); i += 3 {
		if r.blanked[fields[i]] {
			return false, nil
		}
	}
	return true, nil
}
