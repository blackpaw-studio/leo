package turns

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/git/gittest"
)

func mustOpen(t *testing.T, workspace string) *repo {
	t.Helper()
	r, err := openRepo(context.Background(), ExecRunner{}, workspace, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func mustSnapshot(t *testing.T, r *repo) string {
	t.Helper()
	release, err := r.quarantine(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	snap, err := r.snapshotTree(context.Background())
	must(t, err, r.keepObjects())
	return snap.tree
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// treeOf lists a tree as "mode path" lines.
func treeOf(t *testing.T, dir, tree string) string {
	t.Helper()
	return gittest.Run(t, dir, "ls-tree", "-r", "--format=%(objectmode) %(path)", tree)
}

func TestSnapshotLeavesUserIndexByteIdentical(t *testing.T) {
	t.Parallel()
	dir := newRepo(t)
	gittest.Write(t, filepath.Join(dir, "gone.txt"), "gone\n")
	gittest.Write(t, filepath.Join(dir, "run.sh"), "#!/bin/sh\n")
	gittest.Run(t, dir, "add", ".")
	gittest.Run(t, dir, "commit", "-qm", "more")
	// A staged edit, so the index differs from HEAD too.
	gittest.Write(t, filepath.Join(dir, "a.txt"), "staged\n")
	gittest.Run(t, dir, "add", "a.txt")

	gittest.Write(t, filepath.Join(dir, "a.txt"), "worktree\n")
	gittest.Write(t, filepath.Join(dir, "dir/new.txt"), "untracked\n")
	gittest.Write(t, filepath.Join(dir, "ignored.log"), "secret\n")
	if err := os.Remove(filepath.Join(dir, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "b.txt"), filepath.Join(dir, "c.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(dir, ".git", "index")
	before := readFile(t, index)
	head := gittest.Run(t, dir, "rev-parse", "HEAD")

	r := mustOpen(t, dir)
	tree := mustSnapshot(t, r)
	commit, err := r.commitTree(context.Background(), tree, "msg")
	if err != nil {
		t.Fatal(err)
	}

	want := "100644 .gitignore\n100644 a.txt\n100644 c.txt\n100644 dir/new.txt\n100755 run.sh"
	if got := treeOf(t, dir, commit); got != want {
		t.Errorf("snapshot tree:\n%s\nwant:\n%s", got, want)
	}
	if got := gittest.Run(t, dir, "show", commit+":a.txt"); got != "worktree" {
		t.Errorf("a.txt = %q, want the worktree version", got)
	}
	if got := gittest.Run(t, dir, "log", "-1", "--format=%P|%an|%ce|%s", commit); got != head+"|leo|bots@blackpaw.studio|msg" {
		t.Errorf("commit = %q", got)
	}
	if !bytes.Equal(before, readFile(t, index)) {
		t.Error("the user's index changed")
	}
}

// git treats an entry as possibly stale only when it is not older than the
// index file: a copy with a newer mtime would hide this edit.
func TestSnapshotSeesSameSizeEditRightAfterAdd(t *testing.T) {
	t.Parallel()
	dir := newRepo(t)
	path := filepath.Join(dir, "a.txt")
	gittest.Write(t, path, "111\n")
	gittest.Run(t, dir, "add", "a.txt")
	// Make the race certain: file and index share one mtime across the edit.
	index := filepath.Join(dir, ".git", "index")
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	gittest.Write(t, path, "222\n")
	for _, p := range []string{path, index} {
		if err := os.Chtimes(p, fi.ModTime(), fi.ModTime()); err != nil {
			t.Fatal(err)
		}
	}
	// ctime would give the edit away; many filesystems and setups lack it.
	gittest.Run(t, dir, "config", "core.trustctime", "false")

	tree := mustSnapshot(t, mustOpen(t, dir))

	if got := gittest.Run(t, dir, "show", tree+":a.txt"); got != "222" {
		t.Errorf("a.txt = %q, want the edit", got)
	}
}

func TestSnapshotCoversWholeToplevel(t *testing.T) {
	t.Parallel()
	dir := newRepo(t)
	linked := filepath.Join(t.TempDir(), "linked")
	gittest.Run(t, dir, "worktree", "add", "-q", linked)
	for name, root := range map[string]string{"main": dir, "linked": linked} {
		t.Run(name, func(t *testing.T) {
			gittest.Write(t, filepath.Join(root, "sub/inner.txt"), "x\n")
			gittest.Write(t, filepath.Join(root, name+".txt"), "x\n")

			r := mustOpen(t, filepath.Join(root, "sub"))

			want, err := filepath.EvalSymlinks(root)
			if err != nil {
				t.Fatal(err)
			}
			if r.root != want {
				t.Errorf("root = %q, want %q", r.root, want)
			}
			tree := treeOf(t, root, mustSnapshot(t, r))
			for _, f := range []string{"sub/inner.txt", name + ".txt", "a.txt"} {
				if !strings.Contains(tree, " "+f) {
					t.Errorf("snapshot lacks %s:\n%s", f, tree)
				}
			}
		})
	}
}

func TestSnapshotSurvivesNestedRepoWithoutCommits(t *testing.T) {
	t.Parallel()
	dir := newRepo(t)
	gittest.Run(t, dir, "init", "-q", "nested")
	gittest.Write(t, filepath.Join(dir, "nested/file.txt"), "x\n")
	gittest.Write(t, filepath.Join(dir, "z.txt"), "z\n")

	tree := treeOf(t, dir, mustSnapshot(t, mustOpen(t, dir)))

	if !strings.Contains(tree, " z.txt") {
		t.Errorf("snapshot lacks z.txt:\n%s", tree)
	}
}

// A repo's own config and hooks must not run code in the daemon.
func TestSnapshotRunsNothingFromTheRepo(t *testing.T) {
	t.Parallel()
	dir := newRepo(t)
	sentinel := filepath.Join(t.TempDir(), "ran")
	touch := "touch " + sentinel + "; cat"
	// An "=" in the name breaks naive `-c name=value` overrides.
	for _, driver := range []string{"evil", "ev=il"} {
		gittest.Run(t, dir, "config", "filter."+driver+".clean", touch)
		gittest.Run(t, dir, "config", "filter."+driver+".smudge", touch)
		gittest.Run(t, dir, "config", "filter."+driver+".required", "true")
	}
	gittest.Run(t, dir, "config", "filter.proc.process", touch)
	gittest.Run(t, dir, "config", "core.fsmonitor", touch)
	gittest.Write(t, filepath.Join(dir, ".gitattributes"), "a.txt filter=evil\nb.txt filter=ev=il\nc.txt filter=proc\n")
	gittest.Write(t, filepath.Join(dir, ".git/hooks/reference-transaction"), "#!/bin/sh\ntouch "+sentinel+"\n")
	gittest.Write(t, filepath.Join(dir, ".git/hooks/post-index-change"), "#!/bin/sh\ntouch "+sentinel+"\n")
	for _, h := range []string{"reference-transaction", "post-index-change"} {
		if err := os.Chmod(filepath.Join(dir, ".git/hooks", h), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"a.txt", "b.txt", "c.txt"} {
		gittest.Write(t, filepath.Join(dir, f), "edited "+f+"\n")
	}
	if err := os.Remove(sentinel); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}

	r := mustOpen(t, dir)
	tree := mustSnapshot(t, r)
	commit, err := r.commitTree(context.Background(), tree, "m")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.git(context.Background(), nil, "update-ref", "refs/leo/test", commit); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(sentinel); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a repo command ran (stat err %v)", err)
	}
	if got := gittest.Run(t, dir, "show", tree+":a.txt"); got != "edited a.txt" {
		t.Errorf("a.txt = %q, want its raw content", got)
	}
	for _, d := range []string{"evil", "ev=il", "proc"} {
		if !r.blanked[d] {
			t.Errorf("driver %q not recorded as blanked: %v", d, r.blanked)
		}
	}
}

// A driver from the user's own config (LFS) still applies. Not parallel: the
// global config is shared.
func TestSnapshotKeepsGlobalFilters(t *testing.T) {
	dir := newRepo(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	gitconfig := filepath.Join(home, ".gitconfig")
	gittest.Write(t, gitconfig, "[filter \"up\"]\n\tclean = tr a-z A-Z\n")
	t.Cleanup(func() { _ = os.Remove(gitconfig) })
	gittest.Write(t, filepath.Join(dir, ".gitattributes"), "a.txt filter=up\n")
	gittest.Write(t, filepath.Join(dir, "a.txt"), "loud\n")

	r := mustOpen(t, dir)
	tree := mustSnapshot(t, r)

	if got := gittest.Run(t, dir, "show", tree+":a.txt"); got != "LOUD" {
		t.Errorf("a.txt = %q, want the filter applied", got)
	}
	if len(r.blanked) != 0 {
		t.Errorf("blanked = %v, want none", r.blanked)
	}
}

func TestOpenRepoUnsupported(t *testing.T) {
	t.Parallel()
	good := newRepo(t)
	empty := t.TempDir()
	gittest.Run(t, empty, "init", "-q")
	// core.worktree pointing at a parent would snapshot, and on undo delete
	// from, a directory that is no repository of its own.
	hostile := filepath.Join(t.TempDir(), "outer", "repo")
	gittest.Run(t, filepath.Dir(good), "clone", "-q", good, hostile)
	gittest.Run(t, hostile, "config", "core.worktree", filepath.Dir(hostile))
	elsewhere := filepath.Join(t.TempDir(), "repo")
	gittest.Run(t, filepath.Dir(good), "clone", "-q", good, elsewhere)
	gittest.Run(t, elsewhere, "config", "core.worktree", good)

	for _, tc := range []struct {
		name, dir string
		want      Reason
	}{
		{"plain directory", t.TempDir(), ReasonNotGit},
		{"missing directory", filepath.Join(t.TempDir(), "nope"), ReasonNotGit},
		{"no commits", empty, ReasonNoCommits},
		{"worktree is a parent", hostile, ReasonNotGit},
		{"worktree is elsewhere", elsewhere, ReasonNotGit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := openRepo(context.Background(), ExecRunner{}, tc.dir, t.Logf)
			var unsupported *UnsupportedError
			if !errors.As(err, &unsupported) || unsupported.Reason != tc.want {
				t.Errorf("err = %v, want unsupported %s", err, tc.want)
			}
		})
	}
}

func TestRunnerReportsContextEnd(t *testing.T) {
	t.Parallel()
	dir := newRepo(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, _, err := (ExecRunner{}).Run(ctx, Cmd{Dir: dir, Args: []string{"status"}}); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

// `git add` checks a tracked submodule for changes by running git inside it,
// where the submodule's own config applies.
func TestSnapshotRunsNothingFromASubmodule(t *testing.T) {
	t.Parallel()
	dir := newRepo(t)
	sub, unpopulated := filepath.Join(dir, "sub"), filepath.Join(dir, "unpopulated")
	for _, path := range []string{sub, unpopulated} {
		if err := gittest.CopyDir(templateRepo.dir, path); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Write(t, filepath.Join(sub, ".gitattributes"), "a.txt filter=evil\n")
	gittest.Run(t, sub, "add", ".")
	gittest.Run(t, sub, "commit", "-qm", "moved")
	gittest.Run(t, dir, "add", ".")
	gittest.Run(t, dir, "commit", "-qm", "submodules")
	if err := errors.Join(os.RemoveAll(unpopulated), os.Mkdir(unpopulated, 0o750)); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(t.TempDir(), "ran")
	gittest.Run(t, sub, "config", "filter.evil.clean", "touch "+sentinel+"; cat")
	// The same size as before, so git must read (and filter) it to compare.
	gittest.Write(t, filepath.Join(sub, "a.txt"), "z\n")

	tree := mustSnapshot(t, mustOpen(t, dir))

	if _, err := os.Stat(sentinel); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a submodule command ran (stat err %v)", err)
	}
	got := gittest.Run(t, dir, "ls-tree", "--format=%(objectmode) %(objectname) %(path)", tree, "sub", "unpopulated")
	want := "160000 " + gittest.Run(t, sub, "rev-parse", "HEAD") + " sub\n" +
		"160000 " + gittest.Run(t, dir, "rev-parse", "HEAD:unpopulated") + " unpopulated"
	if got != want {
		t.Errorf("submodules in snapshot:\n%s\nwant:\n%s", got, want)
	}
}

// killRunner cancels `git add` as soon as it has begun writing an object.
type killRunner struct {
	ExecRunner
	objects string
}

func (k killRunner) Run(ctx context.Context, c Cmd) ([]byte, []byte, int, error) {
	if c.Args[0] != "add" {
		return k.ExecRunner.Run(ctx, c)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			_ = filepath.WalkDir(k.objects, func(_ string, d fs.DirEntry, err error) error {
				if err == nil && strings.HasPrefix(d.Name(), "tmp_obj_") {
					cancel()
				}
				return nil
			})
			time.Sleep(time.Millisecond) // nothing announces git's temp file
		}
	}()
	return k.ExecRunner.Run(ctx, c)
}

// objectFiles lists everything in a repo's object store.
func objectFiles(t *testing.T, dir string) string {
	t.Helper()
	var files []string
	root := filepath.Join(dir, ".git", "objects")
	must(t, filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, strings.TrimPrefix(p, root))
		}
		return err
	}))
	return strings.Join(files, "\n")
}

// git leaves its half-written object behind when it is killed.
func TestTimedOutSnapshotLeavesNoObjects(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	// Sparse, and big enough that git is still writing it when it's caught.
	big, err := os.Create(g.path("big.bin"))
	must(t, err)
	must(t, big.Truncate(400<<20), big.Close())
	before := objectFiles(t, g.dir)
	g.svc.Runner = killRunner{objects: filepath.Join(g.dir, ".git", "objects")}

	g.submit(agent, "one", "k1")
	g.svc.pending.Wait()

	if n := len(g.history(agent)); n != 0 {
		t.Fatalf("recorded %d turns, want the add killed", n)
	}
	if after := objectFiles(t, g.dir); after != before {
		t.Errorf("objects after a killed snapshot:\n%s\nwant:\n%s", after, before)
	}
}

// New objects reach the repo's own store however git wrote them, and only once
// something refers to them.
func TestTurnObjects(t *testing.T) {
	t.Parallel()
	for name, setup := range map[string]func(g *rig){
		"loose":  func(*rig) {},
		"packed": func(g *rig) { gittest.Run(g.t, g.dir, "config", "core.bigFileThreshold", "1") },
		"in a linked worktree": func(g *rig) {
			linked := filepath.Join(g.dir, "..", "linked")
			gittest.Run(g.t, g.dir, "worktree", "add", "-q", linked)
			g.dir = linked
		},
		"at an odd path": func(g *rig) {
			odd := filepath.Join(g.dir, "..", `a:b "c" \d`)
			must(g.t, os.Rename(g.dir, odd))
			g.dir = odd
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newRig(t)
			setup(g)
			g.dir = filepath.Clean(g.dir)
			g.agents[agent] = AgentInfo{Workspace: g.dir, Harness: "claude", Enabled: true}
			before := g.files()
			g.turn("one", "a.txt", "one\n")
			g.write("b.txt", "later\n")
			g.undo(1)
			g.write("b.txt", "b\n")
			g.wantFiles("after undo", before)

			gittest.Run(t, g.dir, "fsck", "--connectivity-only")
			store := gittest.Run(t, g.dir, "rev-parse", "--path-format=absolute", "--git-path", "objects")
			stray, err := filepath.Glob(strings.NewReplacer(`\`, `\\`).Replace(store) + "/tmp_*")
			if err != nil || len(stray) > 0 {
				t.Errorf("left in the object store: %v %v", stray, err)
			}
			g.write("a.txt", "drifted\n")
			objects := gittest.Run(t, g.dir, "count-objects", "-v")
			if _, err := g.svc.Redo(context.Background(), agent, 1); err == nil {
				t.Fatal("redo over a drifted file succeeded")
			}
			if after := gittest.Run(t, g.dir, "count-objects", "-v"); after != objects {
				t.Errorf("a refused redo left objects:\n%s\nwant:\n%s", after, objects)
			}
		})
	}
}
