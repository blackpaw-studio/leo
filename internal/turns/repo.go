package turns

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Reason says why an agent's workspace has no turn snapshots.
type Reason string

const (
	ReasonNotGit    Reason = "not_git"
	ReasonNoCommits Reason = "no_commits"
	ReasonHarness   Reason = "harness"
	ReasonDisabled  Reason = "disabled"
)

// UnsupportedError reports a workspace or agent snapshots don't cover.
type UnsupportedError struct{ Reason Reason }

func (e *UnsupportedError) Error() string {
	return "turn snapshots are unsupported: " + string(e.Reason)
}

// repo is one git work tree, opened for a single operation: HEAD and the
// repository's filter config are read once, at open.
type repo struct {
	runner Runner
	root   string // the symlink-resolved toplevel
	head   string // HEAD's full commit id
	// env blanks the filter drivers the repository itself defines.
	env     []string
	blanked map[string]bool
	logf    func(format string, args ...any)
	// store is the repository's object directory, and objects the one new
	// objects go to while a quarantine is active; see quarantine.
	store, objects string
}

// toplevel finds the work tree holding workspace, symlinks resolved. The tree
// must hold workspace and its own .git entry: a repository's core.worktree can
// name any directory, and undo removes files from the one it is given.
func toplevel(ctx context.Context, runner Runner, workspace string) (string, error) {
	notGit := &UnsupportedError{Reason: ReasonNotGit}
	if !filepath.IsAbs(workspace) {
		return "", notGit
	}
	ws, err := filepath.EvalSymlinks(workspace)
	if errors.Is(err, os.ErrNotExist) {
		return "", notGit
	}
	if err != nil {
		return "", fmt.Errorf("resolving workspace: %w", err)
	}
	out, _, exit, err := runner.Run(ctx, Cmd{Dir: ws, Args: []string{"rev-parse", "--show-toplevel"}})
	if err != nil {
		return "", err
	}
	named := strings.TrimSuffix(string(out), "\n")
	if exit != 0 || named == "" {
		return "", notGit
	}
	root, err := filepath.EvalSymlinks(named)
	if err != nil {
		return "", fmt.Errorf("resolving work tree: %w", err)
	}
	rel, err := filepath.Rel(root, ws)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", notGit
	}
	if _, err := os.Lstat(filepath.Join(root, ".git")); err != nil {
		return "", notGit
	}
	return root, nil
}

// openRepo opens the work tree holding workspace. A workspace snapshots can't
// cover is an *UnsupportedError.
func openRepo(ctx context.Context, runner Runner, workspace string, logf func(string, ...any)) (*repo, error) {
	root, err := toplevel(ctx, runner, workspace)
	if err != nil {
		return nil, err
	}
	r := &repo{runner: runner, root: root, logf: logf}
	out, _, exit, err := r.run(ctx, nil, nil, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil {
		return nil, err
	}
	if exit != 0 {
		return nil, &UnsupportedError{Reason: ReasonNoCommits}
	}
	r.head = strings.TrimSpace(string(out))
	if err := r.blankFilters(ctx); err != nil {
		return nil, err
	}
	return r, nil
}

// blankFilters turns off every filter driver the repository's own config
// defines: `git add` and checkouts would run its commands inside the daemon.
// Drivers from the user's global or system config (LFS) stay. Overrides go in
// GIT_CONFIG_* variables, since `-c` misreads a driver name holding "=".
func (r *repo) blankFilters(ctx context.Context) error {
	out, stderr, exit, err := r.run(ctx, nil, nil, "config", "--show-scope", "-z", "--get-regexp", `^filter\.`)
	if err != nil {
		return err
	}
	if exit == 1 { // no filters
		return nil
	}
	if exit != 0 {
		return exitError("config", exit, stderr)
	}
	fields := strings.Split(string(out), "\x00")
	blanked := map[string]bool{}
	for i := 0; i+1 < len(fields); i += 2 {
		scope := fields[i]
		key, _, _ := strings.Cut(fields[i+1], "\n")
		if scope == "system" || scope == "global" {
			continue
		}
		name := strings.TrimPrefix(key, "filter.")
		if dot := strings.LastIndexByte(name, '.'); dot > 0 {
			blanked[name[:dot]] = true
		}
	}
	var pairs []string
	for name := range blanked {
		for _, kv := range [][2]string{{"clean", ""}, {"smudge", ""}, {"process", ""}, {"required", "false"}} {
			n := strconv.Itoa(len(pairs) / 2)
			pairs = append(pairs, "GIT_CONFIG_KEY_"+n+"=filter."+name+"."+kv[0], "GIT_CONFIG_VALUE_"+n+"="+kv[1])
		}
	}
	if len(pairs) > 0 {
		pairs = append(pairs, "GIT_CONFIG_COUNT="+strconv.Itoa(len(pairs)/2))
		r.env = pairs
	}
	r.blanked = blanked
	return nil
}

// cmd is a git command at the toplevel with the repo's filters blanked.
func (r *repo) cmd(env []string, stdin io.Reader, args ...string) Cmd {
	return Cmd{Dir: r.root, Env: slices.Concat(r.env, r.objectsEnv(), env), Stdin: stdin, Args: args}
}

func (r *repo) run(ctx context.Context, env []string, stdin io.Reader, args ...string) (stdout, stderr []byte, exit int, err error) {
	return r.runner.Run(ctx, r.cmd(env, stdin, args...))
}

// git is run for commands that must exit 0.
func (r *repo) git(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	return r.gitEnv(ctx, nil, stdin, args...)
}

func (r *repo) gitEnv(ctx context.Context, env []string, stdin io.Reader, args ...string) ([]byte, error) {
	out, stderr, exit, err := r.run(ctx, env, stdin, args...)
	if err != nil {
		return nil, err
	}
	if exit != 0 {
		return nil, exitError(args[0], exit, stderr)
	}
	return out, nil
}

// withTempIndex runs fn with the path of an index file in a private temp dir;
// the file does not exist yet.
func withTempIndex(fn func(path string) error) error {
	dir, err := os.MkdirTemp("", "leo-turns-")
	if err != nil {
		return fmt.Errorf("creating temp index dir: %w", err)
	}
	defer os.RemoveAll(dir)
	return fn(filepath.Join(dir, "index"))
}

func indexEnv(path string) []string { return []string{"GIT_INDEX_FILE=" + path} }

// snapshot is the work tree written as a tree object.
type snapshot struct {
	tree string
	// missing are the paths git could not add: the files at or under them
	// exist, but the tree lacks them or holds an older version. See
	// repo.missingPaths.
	missing []string
}

// snapshotTree records the work tree, tracked and untracked but not ignored
// files. It works in a copy of the user's index, whose stat cache keeps large
// repos fast. Callers hold a quarantine.
func (r *repo) snapshotTree(ctx context.Context) (snapshot, error) {
	var snap snapshot
	err := withTempIndex(func(index string) error {
		if err := r.copyUserIndex(ctx, index); err != nil {
			return err
		}
		if err := r.forgetSubmodules(ctx, index); err != nil {
			return err
		}
		// Exit 1 means some path could not be added (an unreadable file, a
		// nested repo without commits); the rest was.
		_, stderr, exit, err := r.run(ctx, indexEnv(index), nil, "add", "-A", "--ignore-errors")
		if err != nil {
			return err
		}
		if exit > 1 {
			return exitError("add", exit, stderr)
		}
		if exit == 1 || bytes.Contains(stderr, []byte(unreadableDir)) {
			r.logf("turns: snapshot of %q is missing some paths: %v", r.root, exitError("add", exit, stderr))
			if snap.missing, err = r.missingPaths(ctx, index, string(stderr)); err != nil {
				return err
			}
		}
		out, err := r.gitEnv(ctx, indexEnv(index), nil, "write-tree")
		snap.tree = strings.TrimSpace(string(out))
		return err
	})
	return snap, err
}

const (
	// unreadableDir starts the warning for a directory `git add` skipped; it
	// still exits 0.
	unreadableDir = "warning: could not open directory '"
	// everyPath stands for the whole tree among missing paths.
	everyPath = "."
	// maxMissingPaths bounds the list kept in a turn's metadata.
	maxMissingPaths = 100
)

// missingPaths names what an incomplete `git add` into index, with the given
// stderr, left out. When that can't be told or stored exactly it is everyPath.
func (r *repo) missingPaths(ctx context.Context, index, stderr string) ([]string, error) {
	out, err := r.gitEnv(ctx, indexEnv(index), nil, "ls-files", "-z", "--others", "--modified", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	paths := nulFields(out)
	for line := range strings.Lines(stderr) {
		if rest, ok := strings.CutPrefix(line, unreadableDir); ok {
			end := strings.LastIndex(rest, "/': ")
			if end < 0 {
				return []string{everyPath}, nil
			}
			paths = append(paths, rest[:end])
		}
	}
	if len(paths) == 0 || len(paths) > maxMissingPaths {
		return []string{everyPath}, nil
	}
	for i, p := range paths {
		if !utf8.ValidString(p) { // JSON would change it
			return []string{everyPath}, nil
		}
		paths[i] = strings.TrimSuffix(p, "/")
	}
	return paths, nil
}

// isMissing reports whether p is at or under one of the missing paths, under
// any casing.
func isMissing(p string, missing []string) bool {
	p = strings.ToLower(p) + "/"
	return slices.ContainsFunc(missing, func(m string) bool {
		return m == everyPath || strings.HasPrefix(p, strings.ToLower(m)+"/")
	})
}

const modeGitlink = "160000"

// forgetSubmodules drops checked-out submodules from the index at path, so
// `git add` records each again at its HEAD, as it would a new one. For a
// submodule already in the index it would instead run `git status` inside it,
// and with that the filter commands of the submodule's own config.
func (r *repo) forgetSubmodules(ctx context.Context, index string) error {
	entries, err := r.indexEntries(ctx, indexEnv(index))
	if err != nil {
		return err
	}
	var paths []string
	for _, e := range entries {
		if e.mode != modeGitlink {
			continue
		}
		if _, err := os.Lstat(filepath.Join(r.root, e.path, ".git")); err == nil {
			paths = append(paths, e.path)
		}
	}
	if len(paths) == 0 {
		return nil
	}
	_, err = r.gitEnv(ctx, indexEnv(index), nulList(paths), "update-index", "-z", "--force-remove", "--stdin")
	return err
}

// copyUserIndex copies the work tree's index to dst with its mtime: git
// re-reads a file whose mtime is not older than the index's, so a newer copy
// would hide same-size edits made right after a `git add`.
func (r *repo) copyUserIndex(ctx context.Context, dst string) error {
	out, err := r.git(ctx, nil, "rev-parse", "--git-path", "index")
	if err != nil {
		return err
	}
	src := strings.TrimSuffix(string(out), "\n")
	if !filepath.IsAbs(src) {
		src = filepath.Join(r.root, src)
	}
	in, err := os.Open(src) // #nosec G304 -- the repository's own index, as git names it
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("opening index: %w", err)
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return fmt.Errorf("reading index: %w", err)
	}
	to, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- in our own temp dir
	if err != nil {
		return fmt.Errorf("copying index: %w", err)
	}
	_, err = io.Copy(to, in)
	if err := errors.Join(err, to.Close()); err != nil {
		return fmt.Errorf("copying index: %w", err)
	}
	if err := os.Chtimes(dst, fi.ModTime(), fi.ModTime()); err != nil {
		return fmt.Errorf("copying index: %w", err)
	}
	return nil
}

// commitTree commits tree on top of HEAD without touching any ref.
func (r *repo) commitTree(ctx context.Context, tree, message string) (string, error) {
	out, err := r.git(ctx, strings.NewReader(message), "commit-tree", "-p", r.head, "-F", "-", tree)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
