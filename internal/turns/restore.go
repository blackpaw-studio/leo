package turns

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// A restore puts the paths one turn changed back to a target tree. All of it
// is worked out before the first file is touched; anything on disk that the
// snapshots don't hold makes it refuse.

// change is one path's entry on both sides of a tree diff.
type change struct{ from, to entry }

// treeDiff maps every path that differs between two trees.
func (r *repo) treeDiff(ctx context.Context, from, to string) (map[string]change, error) {
	out, err := r.git(ctx, nil, "diff-tree", "-r", "--raw", "--no-renames", "-z", from, to)
	if err != nil {
		return nil, err
	}
	fields := nulFields(out)
	changes := map[string]change{}
	for i := 0; i+1 < len(fields); i += 2 {
		head := strings.Fields(strings.TrimPrefix(fields[i], ":"))
		if len(head) != 5 {
			return nil, errDiffOutput
		}
		changes[fields[i+1]] = change{from: treeEntry(head[0], head[2]), to: treeEntry(head[1], head[3])}
	}
	return changes, nil
}

func treeEntry(mode, id string) entry {
	if strings.Trim(mode, "0") == "" {
		return entry{}
	}
	return entry{mode: mode, id: id}
}

// side is one tree's entries for the turn's paths, held as its difference
// from the turn's base.
type side struct{ base, diff map[string]change }

func (s side) at(p string) entry {
	if c, ok := s.diff[p]; ok {
		return c.to
	}
	return s.base[p].from
}

// withDiskNames corrects a snapshot for a case-insensitive filesystem, where
// git reports a file under the casing the user's index has rather than the one
// on disk.
func (s side) withDiskNames(found map[string]presence) side {
	diff := map[string]change{}
	maps.Copy(diff, s.diff)
	for p, at := range found {
		_, known := found[at.at]
		if at.kind != blocked || !known || at.at == p || !strings.EqualFold(at.at, p) {
			continue
		}
		if now := s.at(p); s.at(at.at) == (entry{}) {
			diff[at.at] = change{to: now}
			diff[p] = change{}
		}
	}
	return side{base: s.base, diff: diff}
}

// restoreRequest names the trees of an undo or redo of one turn.
type restoreRequest struct {
	base, end string // the turn's own trees
	expected  string // what the work tree must hold
	target    string // what it gets
	current   string // what it holds
	// resume accepts paths that already are at the target, as an undo that
	// failed midway leaves them.
	resume bool
	// interrupted accepts files that an interrupted restore was writing.
	interrupted bool
	// workspace is the agent's working directory, never removed.
	workspace string
}

// restorePlan is a restore ready to run.
type restorePlan struct {
	target    string
	workspace string
	// paths are what the restore answers for: the turn's paths, less those
	// deliberately left alone.
	paths  []string
	want   map[string]entry
	remove []string
	write  []string
}

// turnPaths are the paths a turn changed. Submodule pointers are left out:
// git records which commit a nested repo is at, not its files.
func (r *repo) turnPaths(ctx context.Context, base, end string) (map[string]change, error) {
	changes, err := r.treeDiff(ctx, base, end)
	if err != nil {
		return nil, err
	}
	for p, c := range changes {
		if c.from.mode == modeGitlink || c.to.mode == modeGitlink {
			delete(changes, p)
			continue
		}
		if err := checkPath(p); err != nil {
			return nil, err
		}
	}
	return changes, nil
}

// checkPath refuses paths no snapshot can hold. The refs are the repository's
// to rewrite, and these paths get removed.
func checkPath(p string) error {
	for part := range strings.SplitSeq(p, "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return fmt.Errorf("refusing path %q in a turn snapshot", p)
		}
	}
	return nil
}

// planRestore works out a restore, or the paths that stand against it.
func (r *repo) planRestore(ctx context.Context, root *os.Root, req restoreRequest) (plan restorePlan, drifted []string, err error) {
	changes, err := r.turnPaths(ctx, req.base, req.end)
	if err != nil {
		return restorePlan{}, nil, err
	}
	sides := map[string]side{req.base: {base: changes}, req.end: {base: changes, diff: changes}}
	for _, tree := range []string{req.target, req.current, r.head} {
		if _, ok := sides[tree]; ok {
			continue
		}
		diff, err := r.treeDiff(ctx, req.base, tree)
		if err != nil {
			return restorePlan{}, nil, err
		}
		sides[tree] = side{base: changes, diff: diff}
	}
	expected, target, current := sides[req.expected], sides[req.target], sides[req.current]
	paths := slices.Sorted(maps.Keys(changes))

	d := newDisk(root)
	found := map[string]presence{}
	var files []string
	for _, p := range paths {
		if found[p], err = d.look(p); err != nil {
			return restorePlan{}, nil, err
		}
		if found[p].kind == aFile {
			files = append(files, p)
		}
	}
	onDisk, err := r.diskEntries(ctx, files)
	if err != nil {
		return restorePlan{}, nil, err
	}
	current = current.withDiskNames(found)

	plan = restorePlan{target: req.target, workspace: req.workspace, want: map[string]entry{}}
	drift := map[string]bool{}
	var removable []string
	for _, p := range paths {
		want, now := target.at(p), current.at(p)
		plan.want[p] = want
		changed := now != expected.at(p) && (!req.resume || now != want)
		if changed && req.interrupted && onDisk[p] == now {
			half, err := r.halfWritten(ctx, root, p, found[p], map[string]entry{req.expected: expected.at(p), req.target: want})
			if err != nil {
				return restorePlan{}, nil, err
			}
			changed = !half
		}
		switch {
		case found[p].kind == foreign, changed,
			// Something git doesn't see: an ignored file, an edit behind
			// assume-unchanged. Harmless if it is what we'd write anyway.
			onDisk[p] != now && onDisk[p] != want:
			drift[p] = true
		case onDisk[p] == want:
		case want == entry{}:
			removable = append(removable, p)
		default:
			plan.write = append(plan.write, p)
		}
	}
	staged, err := r.stagedSince(ctx, changes, sides[r.head])
	if err != nil {
		return restorePlan{}, nil, err
	}
	for _, p := range staged {
		drift[p] = true
	}

	// A file ignored under the target's rules only looks like the turn's work:
	// a snapshot can't tell a new file from one the turn brought into view, by
	// changing a .gitignore or with `git add -f`. The file stays.
	kept, err := r.ignoredAtTarget(ctx, req.current, changes, target, removable)
	if err != nil {
		return restorePlan{}, nil, err
	}
	removing := map[string]bool{}
	for _, p := range removable {
		if !kept[p] {
			plan.remove = append(plan.remove, p)
			removing[p] = true
		}
	}
	for _, p := range paths {
		if !kept[p] {
			plan.paths = append(plan.paths, p)
		}
	}
	for _, p := range plan.write {
		clear, err := d.clearFor(found[p], removing, plan.holdsWorkspace)
		if err != nil {
			return restorePlan{}, nil, err
		}
		if !clear {
			drift[p] = true
		}
	}
	return plan, slices.Sorted(maps.Keys(drift)), nil
}

// halfWritten reports whether p is as an interrupted restore leaves a file it
// was writing from one of trees: removed, or cut short.
func (r *repo) halfWritten(ctx context.Context, root *os.Root, p string, at presence, trees map[string]entry) (bool, error) {
	if at.kind != aFile {
		return at.kind == absent, nil
	}
	if fi, err := root.Lstat(p); err != nil || !fi.Mode().IsRegular() {
		return false, err
	}
	for tree, e := range trees {
		if !strings.HasPrefix(e.mode, "100") { // a regular file's
			continue
		}
		if cut, err := r.cutShort(ctx, root, tree, p); cut || err != nil {
			return cut, err
		}
	}
	return false, nil
}

// cutShort reports whether the file at p is the start of what a checkout of
// tree writes there.
func (r *repo) cutShort(ctx context.Context, root *os.Root, tree, p string) (bool, error) {
	f, err := root.Open(p)
	if err != nil {
		return false, fmt.Errorf("reading %q: %w", p, err)
	}
	defer func() { _ = f.Close() }()
	cut := false
	err = r.runner.Stream(ctx, r.cmd(nil, nil, "cat-file", "--filters", tree+":"+p), func(whole io.Reader) error {
		got, want := make([]byte, 32<<10), make([]byte, 32<<10)
		for {
			n, err := io.ReadFull(f, got)
			if m, _ := io.ReadFull(whole, want[:n]); m != n || !bytes.Equal(got[:n], want[:n]) {
				return nil
			}
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				cut = true
				return nil
			}
			if err != nil {
				return fmt.Errorf("reading %q: %w", p, err)
			}
		}
	})
	return cut, err
}

// clearFor reports whether a file can be written where at was found, once the
// files in removing are gone. git would silently delete whatever is there.
func (d *disk) clearFor(at presence, removing map[string]bool, inUse func(dir string) bool) (bool, error) {
	switch at.kind {
	case blocked:
		return removing[at.at], nil
	case aDir:
		if inUse(at.at) {
			return false, nil
		}
		return d.onlyHolds(at.at, removing)
	}
	return true, nil
}

// holdsWorkspace reports whether dir is the agent's working directory or an
// ancestor of it.
func (p restorePlan) holdsWorkspace(dir string) bool {
	return dir == p.workspace || strings.HasPrefix(p.workspace, dir+"/")
}

// stagedSince lists the turn's paths whose entry in the user's index is
// neither HEAD's nor the turn's: staged after it, and maybe nowhere else.
func (r *repo) stagedSince(ctx context.Context, changes map[string]change, head side) ([]string, error) {
	entries, err := r.indexEntries(ctx, nil)
	if err != nil {
		return nil, err
	}
	var staged []string
	for _, e := range entries {
		c, ok := changes[e.path]
		if ok && (e.unmerged || (e.entry != c.from && e.entry != c.to && e.entry != head.at(e.path))) {
			staged = append(staged, e.path)
		}
	}
	return staged, nil
}

const ignoreFile = ".gitignore"

// ignoredAtTarget returns which of paths will be ignored once the turn's
// .gitignore changes are restored, tracked or not. When there are such changes
// it evaluates the target's ignore files in a scratch directory, so the work
// tree isn't touched to find out.
func (r *repo) ignoredAtTarget(ctx context.Context, current string, changes map[string]change, target side, paths []string) (map[string]bool, error) {
	var ignored map[string]bool
	var info strings.Builder // update-index --index-info; mode 0 removes
	for p := range changes {
		if path.Base(p) != ignoreFile {
			continue
		}
		e := target.at(p)
		if (e == entry{}) {
			e = entry{mode: "0", id: strings.Repeat("0", len(r.head))}
		}
		info.WriteString(e.mode + " " + e.id + "\t" + p + "\x00")
	}
	if len(paths) == 0 {
		return ignored, nil
	}
	if info.Len() == 0 {
		return r.checkIgnore(ctx, r.root, nil, paths)
	}
	gitDir, err := r.git(ctx, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return nil, err
	}
	err = withTempIndex(func(index string) error {
		env := indexEnv(index)
		if _, err := r.gitEnv(ctx, env, nil, "read-tree", current); err != nil {
			return err
		}
		if _, err := r.gitEnv(ctx, env, strings.NewReader(info.String()), "update-index", "-z", "--index-info"); err != nil {
			return err
		}
		names, err := r.gitEnv(ctx, env, nil, "ls-files", "-z", "--", ":(glob)**/"+ignoreFile)
		if err != nil {
			return err
		}
		scratch := filepath.Join(filepath.Dir(index), "tree")
		if err := os.Mkdir(scratch, 0o700); err != nil {
			return fmt.Errorf("creating scratch tree: %w", err)
		}
		if len(names) > 0 {
			if _, err := r.gitEnv(ctx, env, strings.NewReader(string(names)), "checkout-index", "-z", "--stdin", "--prefix="+scratch+"/"); err != nil {
				return err
			}
		}
		ignored, err = r.checkIgnore(ctx, scratch,
			[]string{"GIT_DIR=" + strings.TrimSuffix(string(gitDir), "\n"), "GIT_WORK_TREE=" + scratch}, paths)
		return err
	})
	return ignored, err
}

// checkIgnore returns which of paths the ignore rules in dir match.
func (r *repo) checkIgnore(ctx context.Context, dir string, env, paths []string) (map[string]bool, error) {
	c := r.cmd(env, nulList(paths), "check-ignore", "--no-index", "-z", "--stdin")
	c.Dir = dir
	out, stderr, exit, err := r.runner.Run(ctx, c)
	if err != nil {
		return nil, err
	}
	if exit > 1 { // 1 means none is ignored
		return nil, exitError("check-ignore", exit, stderr)
	}
	ignored := map[string]bool{}
	for _, p := range nulFields(out) {
		ignored[p] = true
	}
	return ignored, nil
}

// interruptedError is what stopped a restore once it was changing files.
type interruptedError struct{ err error }

func (e *interruptedError) Error() string { return e.err.Error() }

// apply runs the plan. started is called once everything is ready and no file
// has been touched yet; its error stops the restore. An error after that is an
// *interruptedError.
func (r *repo) apply(ctx context.Context, root *os.Root, plan restorePlan, started func() error) error {
	return withTempIndex(func(index string) error {
		if _, err := r.gitEnv(ctx, indexEnv(index), nil, "read-tree", plan.target); err != nil {
			return err
		}
		if err := started(); err != nil {
			return err
		}
		if err := r.writeFiles(ctx, root, index, plan); err != nil {
			return &interruptedError{err}
		}
		return nil
	})
}

// writeFiles removes first, so that a file can replace a directory of removed
// files, or the reverse.
func (r *repo) writeFiles(ctx context.Context, root *os.Root, index string, plan restorePlan) error {
	for _, p := range plan.remove {
		if err := root.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("removing %q: %w", p, err)
		}
	}
	for _, p := range plan.remove {
		pruneEmptyDirs(root, path.Dir(p), plan.holdsWorkspace)
	}
	if len(plan.write) == 0 {
		return nil
	}
	_, err := r.gitEnv(ctx, indexEnv(index), nulList(plan.write), "checkout-index", "-f", "-z", "--stdin")
	return err
}

// pruneEmptyDirs removes dir and its ancestors as long as they are empty.
func pruneEmptyDirs(root *os.Root, dir string, inUse func(dir string) bool) {
	for ; dir != "."; dir = path.Dir(dir) {
		if inUse(dir) {
			return
		}
		fi, err := root.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		// Remove fails on a directory that isn't empty.
		if err != nil || !fi.IsDir() || root.Remove(dir) != nil {
			return
		}
	}
}

// partial is the error for a restore that failed midway, naming the paths not
// at their target; all of them when that can't be told.
func (r *repo) partial(ctx context.Context, root *os.Root, plan restorePlan, cause error) error {
	release, err := r.quarantine(ctx)
	if err != nil {
		return &PartialError{Paths: plan.paths, Err: cause}
	}
	defer release()
	left := []string{}
	d := newDisk(root)
	found := map[string]presenceKind{}
	var files []string
	for _, p := range plan.paths {
		at, err := d.look(p)
		if err != nil {
			return &PartialError{Paths: plan.paths, Err: cause}
		}
		if found[p] = at.kind; at.kind == aFile {
			files = append(files, p)
		}
	}
	onDisk, err := r.diskEntries(ctx, files)
	if err != nil {
		return &PartialError{Paths: plan.paths, Err: cause}
	}
	for _, p := range plan.paths {
		if onDisk[p] != plan.want[p] {
			left = append(left, p)
		}
	}
	return &PartialError{Paths: left, Err: cause}
}
