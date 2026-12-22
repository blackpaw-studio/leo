package turns

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/git/gittest"
)

func (g *rig) undo(seq int) Turn {
	g.t.Helper()
	turn, err := g.svc.Undo(context.Background(), agent, seq)
	if err != nil {
		g.t.Fatalf("undo %d: %v", seq, err)
	}
	return turn
}

func (g *rig) redo(seq int) Turn {
	g.t.Helper()
	turn, err := g.svc.Redo(context.Background(), agent, seq)
	if err != nil {
		g.t.Fatalf("redo %d: %v", seq, err)
	}
	return turn
}

func (g *rig) path(name string) string { return filepath.Join(g.dir, name) }

// files describes the work tree: "name mode content" for files, "name ->
// target" for symlinks and "name/" for directories.
func (g *rig) files() string {
	g.t.Helper()
	var out []string
	err := filepath.WalkDir(g.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == g.dir {
			return err
		}
		rel, _ := filepath.Rel(g.dir, path)
		switch {
		case rel == ".git" && d.IsDir():
			return filepath.SkipDir
		case rel == ".git": // a linked worktree's
		case d.IsDir():
			out = append(out, rel+"/")
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			out = append(out, rel+" -> "+target)
		default:
			fi, err := d.Info()
			if err != nil {
				return err
			}
			exec := "-"
			if fi.Mode()&0o100 != 0 {
				exec = "x"
			}
			out = append(out, rel+" "+exec+" "+string(readFile(g.t, path)))
		}
		return nil
	})
	if err != nil {
		g.t.Fatal(err)
	}
	return strings.Join(out, "\n")
}

func (g *rig) wantFiles(when, want string) {
	g.t.Helper()
	if got := g.files(); got != want {
		g.t.Errorf("%s the work tree is:\n%s\nwant:\n%s", when, got, want)
	}
}

func TestUndoRestoresFilesAndRedoReapplies(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.write("run.sh", "#!/bin/sh\n")
	g.write("swap", "a file\n")
	g.write("tree/leaf.txt", "leaf\n")
	g.write("keep/other.txt", "other\n")
	g.write("ignored.log", "mine\n")
	must(t, os.Symlink("a.txt", g.path("link")))
	gittest.Run(t, g.dir, "add", "a.txt")
	g.write("untouched.txt", "user's\n")
	before := g.files()
	index := readFile(t, g.path(".git/index"))
	head := gittest.Run(t, g.dir, "rev-parse", "HEAD")

	g.submit(agent, "one", "k1")
	g.write("a.txt", "edited\n")
	g.write("deep/er/new.txt", "new\n")
	g.write("keep/new.txt", "new\n")
	must(t,
		os.Remove(g.path("b.txt")),
		os.Chmod(g.path("run.sh"), 0o755),
		os.Remove(g.path("link")), os.Symlink("b.txt", g.path("link")),
		// A file becomes a directory, and a directory a file.
		os.Remove(g.path("swap")),
		os.RemoveAll(g.path("tree")),
	)
	g.write("swap/inside.txt", "inside\n")
	g.write("tree", "now a file\n")
	g.end(agent, "Stop")
	after := g.files()

	if turn := g.undo(1); !turn.Undone || turn.Undoable || !turn.Redoable {
		t.Errorf("undone turn = %+v", turn)
	}
	g.wantFiles("after undo", before)

	if turn := g.redo(1); turn.Undone || !turn.Undoable || turn.Redoable {
		t.Errorf("redone turn = %+v", turn)
	}
	g.wantFiles("after redo", after)

	if !bytes.Equal(index, readFile(t, g.path(".git/index"))) {
		t.Error("the user's index changed")
	}
	if got := gittest.Run(t, g.dir, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD moved from %s to %s", head, got)
	}
	// One each for start, end, undo and redo.
	if n := len(g.published()); n != 4 {
		t.Errorf("published %d events, want 4", n)
	}
}

func TestUndoStacksAndRedoUnwinds(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	states := []string{g.files()}
	for _, n := range []string{"1", "2", "3"} {
		g.turn(n, "a.txt", n+"\n")
		g.write("shared.txt", "")
		states = append(states, g.files())
	}
	// shared.txt was written after turn 1 ended, so it is no turn's.
	states[0] += "\nshared.txt - "

	for _, seq := range []int{3, 2, 1} {
		if _, err := g.svc.Undo(context.Background(), agent, seq-1); !errors.Is(err, ErrNotUndoable) && !errors.Is(err, ErrNotFound) {
			t.Errorf("undo of %d before %d: err = %v", seq-1, seq, err)
		}
		g.undo(seq)
		g.wantFiles("after undo", states[seq-1])
	}
	if _, err := g.svc.Redo(context.Background(), agent, 2); !errors.Is(err, ErrNotRedoable) {
		t.Errorf("redo out of order: err = %v", err)
	}
	for _, seq := range []int{1, 2, 3} {
		g.redo(seq)
		g.wantFiles("after redo", states[seq])
	}
}

func TestUndoRefusesDrift(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		drift func(g *rig)
		want  []string
	}{
		"edited since":  {func(g *rig) { g.write("a.txt", "mine\n") }, []string{"a.txt"}},
		"deleted since": {func(g *rig) { must(g.t, os.Remove(g.path("new.txt"))) }, []string{"new.txt"}},
		"recreated since": {func(g *rig) {
			g.write("b.txt", "mine\n")
			g.write("a.txt", "mine\n")
		}, []string{"a.txt", "b.txt"}},
		"mode changed since": {func(g *rig) { must(g.t, os.Chmod(g.path("a.txt"), 0o755)) }, []string{"a.txt"}},
		"staged since": {func(g *rig) {
			g.write("a.txt", "staged\n")
			gittest.Run(g.t, g.dir, "add", "a.txt")
			g.write("a.txt", "a2\n")
		}, []string{"a.txt"}},
		"ignored since": {func(g *rig) { g.write(".git/info/exclude", "new.txt\n") }, []string{"new.txt"}},
		"recreated and ignored since": {func(g *rig) {
			g.write(".git/info/exclude", "b.txt\n")
			g.write("b.txt", "mine\n")
		}, []string{"b.txt"}},
		"edited behind assume-unchanged": {func(g *rig) {
			gittest.Run(g.t, g.dir, "add", "a.txt")
			gittest.Run(g.t, g.dir, "update-index", "--assume-unchanged", "a.txt")
			g.write("a.txt", "mine\n")
		}, []string{"a.txt"}},
		"a directory with ignored files in the way": {func(g *rig) { g.write("b.txt/ignored.log", "mine\n") }, []string{"b.txt"}},
		"a file where a directory goes":             {func(g *rig) { g.write("dir", "mine\n") }, []string{"dir/gone.txt"}},
		"a symlink where a directory goes": {func(g *rig) {
			must(g.t, os.Mkdir(g.path("real"), 0o750), os.Symlink("real", g.path("dir")))
		}, []string{"dir/gone.txt"}},
		"a repository where a directory goes": {func(g *rig) {
			gittest.Run(g.t, g.dir, "init", "-q", "dir")
		}, []string{"dir/gone.txt"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newRig(t)
			g.write("dir/gone.txt", "gone\n")
			g.submit(agent, "one", "k1")
			g.write("a.txt", "a2\n")
			g.write("new.txt", "new\n")
			must(t, os.Remove(g.path("b.txt")), os.RemoveAll(g.path("dir")))
			g.end(agent, "Stop")
			tc.drift(g)
			before := g.files()

			_, err := g.svc.Undo(context.Background(), agent, 1)

			var drift *DriftError
			if !errors.As(err, &drift) || !slices.Equal(drift.Paths, tc.want) {
				t.Fatalf("err = %v, want drift on %q", err, tc.want)
			}
			g.wantFiles("after a refused undo", before)
			if g.one(agent).undone() {
				t.Error("a refused undo marks the turn undone")
			}
		})
	}
}

func TestRedoRefusesDriftAndExpires(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.turn("one", "a.txt", "one\n")
	g.undo(1)
	g.write("a.txt", "mine\n")
	var drift *DriftError
	if _, err := g.svc.Redo(context.Background(), agent, 1); !errors.As(err, &drift) || !slices.Equal(drift.Paths, []string{"a.txt"}) {
		t.Errorf("redo over an edit: err = %v", err)
	}
	if got := string(readFile(t, g.path("a.txt"))); got != "mine\n" {
		t.Errorf("a.txt = %q, want the edit kept", got)
	}

	g.submit(agent, "two", "k2")
	if _, err := g.svc.Redo(context.Background(), agent, 1); !errors.Is(err, ErrNotRedoable) {
		t.Errorf("redo after a new turn: err = %v", err)
	}
	if _, err := g.svc.Undo(context.Background(), agent, 2); !errors.Is(err, ErrNotUndoable) {
		t.Errorf("undo of a running turn: err = %v", err)
	}
}

// Un-ignoring a file makes it look added by the turn; it was there before.
func TestUndoKeepsFilesTheTurnUnignored(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.write(".gitignore", "ignored.log\n.env\nsub/cache/\n")
	g.write(".env", "SECRET=1\n")
	g.write("sub/cache/blob", "blob\n")
	before := g.files()
	g.submit(agent, "one", "k1")
	g.write(".gitignore", "ignored.log\n")
	g.write("added.txt", "added\n")
	g.end(agent, "Stop")
	after := g.files()

	g.undo(1)
	g.wantFiles("after undo", before)
	g.redo(1)
	g.wantFiles("after redo", after)
	g.undo(1)

	// Now ignored again, an edit to it must survive a redo.
	g.write(".env", "SECRET=2\n")
	var drift *DriftError
	if _, err := g.svc.Redo(context.Background(), agent, 1); !errors.As(err, &drift) || !slices.Equal(drift.Paths, []string{".env"}) {
		t.Errorf("redo over an edited ignored file: err = %v", err)
	}
	if got := string(readFile(t, g.path(".env"))); got != "SECRET=2\n" {
		t.Errorf(".env = %q, want the edit kept", got)
	}
}

// `git add -f` brings a file into view that was there all along.
func TestUndoKeepsIgnoredFilesTheTurnForceAdded(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.write("ignored.log", "from before\n")
	before := g.files()
	g.submit(agent, "one", "k1")
	gittest.Run(t, g.dir, "add", "-f", "ignored.log")
	g.write("new.txt", "new\n")
	g.end(agent, "Stop")
	after := g.files()

	g.undo(1)
	g.wantFiles("after undo", before)
	g.redo(1)
	g.wantFiles("after redo", after)
}

// Ignoring a file that is there makes it look deleted by the turn.
func TestUndoAndRedoKeepFilesTheTurnIgnored(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.write("notes.txt", "notes\n")
	before := g.files()
	g.submit(agent, "one", "k1")
	g.write(".gitignore", "ignored.log\nnotes.txt\n")
	g.end(agent, "Stop")
	after := g.files()

	g.undo(1)
	g.wantFiles("after undo", before)
	g.redo(1)
	g.wantFiles("after redo", after)
}

// The kept file sits in a directory that has to become a file again: nothing
// can satisfy both, so nothing may be touched.
func TestUndoRefusesToReplaceDirectoryOfKeptFiles(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.write(".gitignore", "x/secret\n")
	g.write("x", "a file\n")
	g.submit(agent, "one", "k1")
	must(t, os.Remove(g.path("x")))
	g.write(".gitignore", "")
	g.write("x/secret", "secret\n")
	g.end(agent, "Stop")
	before := g.files()

	var drift *DriftError
	if _, err := g.svc.Undo(context.Background(), agent, 1); !errors.As(err, &drift) || !slices.Equal(drift.Paths, []string{"x"}) {
		t.Errorf("err = %v, want drift on x", err)
	}
	g.wantFiles("after a refused undo", before)
}

func TestUndoCaseOnlyRename(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	before := g.files()
	g.submit(agent, "one", "k1")
	gittest.Run(t, g.dir, "mv", "a.txt", "A.txt")
	g.end(agent, "Stop")
	after := g.files()

	g.undo(1)
	g.wantFiles("after undo", before)
	g.redo(1)
	g.wantFiles("after redo", after)
}

// The agent runs in its workspace: pruning emptied directories must not take
// it away.
func TestUndoKeepsTheWorkspaceDirectory(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	must(t, os.MkdirAll(g.path("work/space"), 0o750))
	g.agents[agent] = AgentInfo{Workspace: g.path("work/space"), Harness: "claude", Enabled: true}
	before := g.files()
	g.turn("one", "work/space/sub/new.txt", "new\n")
	g.undo(1)
	g.wantFiles("after undo", before)
}

func TestSubmodulePointersAreLeftAlone(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	sub := g.path("sub")
	must(t, gittest.CopyDir(templateRepo.dir, sub))
	g.submit(agent, "one", "k1")
	gittest.Write(t, filepath.Join(sub, "a.txt"), "sub\n")
	gittest.Run(t, sub, "commit", "-qam", "in sub")
	g.write("a.txt", "top\n")
	g.end(agent, "Stop")
	head := gittest.Run(t, sub, "rev-parse", "HEAD")

	g.undo(1)

	if got := string(readFile(t, g.path("a.txt"))); got != "a\n" {
		t.Errorf("a.txt = %q, want it undone", got)
	}
	if got := gittest.Run(t, sub, "rev-parse", "HEAD") + string(readFile(t, filepath.Join(sub, "a.txt"))); got != head+"sub\n" {
		t.Errorf("the nested repo changed: %q", got)
	}
}

// Snapshots of a file behind a repo-defined filter hold raw content; writing
// it back could garble the file.
func TestTurnsTouchingRepoFiltersAreNotUndoable(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	gittest.Run(t, g.dir, "config", "filter.crypt.clean", "cat")
	g.write(".gitattributes", "a.txt filter=crypt\n")
	g.turn("one", "a.txt", "one\n")

	if l := g.list(); l.Turns[0].Undoable {
		t.Error("listed as undoable")
	}
	if _, err := g.svc.Undo(context.Background(), agent, 1); !errors.Is(err, ErrNotUndoable) {
		t.Errorf("err = %v, want not undoable", err)
	}
	g.turn("two", "b.txt", "two\n")
	g.undo(2)
}

func TestPartialUndoCanBeRedone(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.submit(agent, "one", "k1")
	g.write("a.txt", "one\n")
	g.write("new.txt", "new\n")
	g.end(agent, "Stop")
	after := g.files()
	g.setIntercept(func(_ context.Context, c Cmd) error {
		if c.Args[0] == "checkout-index" {
			return errors.New("injected checkout failure")
		}
		return nil
	})
	events := len(g.published())

	_, err := g.svc.Undo(context.Background(), agent, 1)

	g.setIntercept(nil)
	var partial *PartialError
	if !errors.As(err, &partial) || !slices.Equal(partial.Paths, []string{"a.txt"}) {
		t.Fatalf("err = %v, want partial with a.txt left", err)
	}
	if !g.one(agent).undone() || len(g.published()) != events+1 {
		t.Error("a partial undo must keep its preundo snapshot and be announced")
	}
	g.redo(1)
	g.wantFiles("after redo", after)
}

func TestUndoUnknown(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	for _, name := range []string{agent, "nobody"} {
		if _, err := g.svc.Undo(context.Background(), name, 1); !errors.Is(err, ErrNotFound) {
			t.Errorf("undo for %s: err = %v", name, err)
		}
	}
}

// Files a base snapshot could not hold were there all the same: once the turn
// makes them visible they look new, and an undo would delete them.
func TestTurnsUncoveringFilesTheBaseMissedAreNotUndoable(t *testing.T) {
	t.Parallel()
	nested := func(commit bool) func(g *rig) {
		return func(g *rig) {
			gittest.Run(g.t, g.dir, "init", "-q", "app")
			g.write("app/main.go", "mine\n")
			if commit {
				gittest.Run(g.t, g.path("app"), "add", ".")
				gittest.Run(g.t, g.path("app"), "commit", "-qm", "x")
			}
		}
	}
	dropGit := func(g *rig) { must(g.t, os.RemoveAll(g.path("app/.git"))) }
	for name, tc := range map[string]struct{ before, during func(g *rig) }{
		"a nested repo becomes plain files":                 {nested(true), dropGit},
		"a nested repo without commits becomes plain files": {nested(false), dropGit},
		"a nested repo is deleted":                          {nested(true), func(g *rig) { must(g.t, os.RemoveAll(g.path("app"))) }},
		"a nested repo without commits before a missed start": {
			func(g *rig) {
				nested(false)(g)
				g.turn("zero", "b.txt", "zero\n")
				g.svc.mu.Lock()
				g.svc.Budget = time.Nanosecond
				g.svc.mu.Unlock()
			}, dropGit,
		},
		"an unreadable directory opens up": {
			func(g *rig) {
				g.write("locked/main.go", "mine\n")
				must(g.t, os.Chmod(g.path("locked"), 0))
				g.t.Cleanup(func() { _ = os.Chmod(g.path("locked"), 0o700) })
			},
			func(g *rig) { must(g.t, os.Chmod(g.path("locked"), 0o700)) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if os.Getuid() == 0 && strings.Contains(name, "unreadable") {
				t.Skip("root reads everything")
			}
			g := newRig(t)
			tc.before(g)
			g.submit(agent, "one", "k1")
			tc.during(g)
			g.write("a.txt", "one\n")
			g.end(agent, "Stop")
			after := g.files()

			l := g.list()
			if l.Turns[0].Undoable {
				t.Error("listed as undoable")
			}
			if _, err := g.svc.Undo(context.Background(), agent, l.Turns[0].Seq); !errors.Is(err, ErrNotUndoable) {
				t.Errorf("err = %v, want not undoable", err)
			}
			g.wantFiles("after a refused undo", after)
		})
	}
}

// A path a snapshot missed only stands against turns that touch it.
func TestUndoBesidePathsTheBaseMissed(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	gittest.Run(t, g.dir, "init", "-q", "app")
	g.write("app/main.go", "mine\n")
	before := g.files()
	g.turn("one", "apple.txt", "one\n")
	g.undo(1)
	g.wantFiles("after undo", before)
}

// interruptRestore makes the next restore die while writing, leaving a.txt as
// a killed git would: gone, or cut short.
func (g *rig) interruptRestore(left string, exists bool) (resume func()) {
	g.setIntercept(func(_ context.Context, c Cmd) error {
		if c.Args[0] != "checkout-index" {
			return nil
		}
		if exists {
			g.write("a.txt", left)
		} else if err := os.Remove(g.path("a.txt")); err != nil {
			return err
		}
		return errors.New("killed")
	})
	return func() { g.setIntercept(nil) }
}

func TestRedoRepairsWhatAnInterruptedRestoreWasWriting(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		left        string
		exists      bool
		duringRedo  bool
		editedSince string
		drift       bool
	}{
		"undo cut a file short":       {left: "base\nba", exists: true},
		"undo had written nothing":    {left: "", exists: true},
		"undo had removed the file":   {},
		"redo cut a file short":       {left: "turn\ntu", exists: true, duringRedo: true},
		"redo had removed the file":   {duringRedo: true},
		"the file was edited since":   {left: "base\nba", exists: true, editedSince: "base\nmine\n", drift: true},
		"the file was extended since": {left: "base\nba", exists: true, editedSince: strings.Repeat("base\n", 101), drift: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newRig(t)
			g.write("a.txt", strings.Repeat("base\n", 100))
			before := g.files()
			g.turn("one", "a.txt", strings.Repeat("turn\n", 100))
			after := g.files()
			restore := g.svc.Undo
			if tc.duringRedo {
				g.undo(1)
				restore = g.svc.Redo
			}
			resume := g.interruptRestore(tc.left, tc.exists)
			_, err := restore(context.Background(), agent, 1)
			resume()
			var partial *PartialError
			if !errors.As(err, &partial) || !slices.Equal(partial.Paths, []string{"a.txt"}) {
				t.Fatalf("err = %v, want partial with a.txt left", err)
			}
			g.restart() // it isn't only known in memory
			if tc.editedSince != "" {
				g.write("a.txt", tc.editedSince)
			}

			if tc.drift {
				var drift *DriftError
				if _, err := g.svc.Redo(context.Background(), agent, 1); !errors.As(err, &drift) {
					t.Errorf("redo = %v, want drift", err)
				}
				return
			}
			g.redo(1)
			g.wantFiles("after redo", after)
			g.undo(1)
			g.wantFiles("after undoing again", before)
		})
	}
}

// After a restore that finished, a file cut short is somebody's edit.
func TestRedoRefusesATruncatedFileAfterACompleteUndo(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(g *rig){
		"truncated": func(g *rig) { g.write("a.txt", "") },
		"deleted":   func(g *rig) { must(g.t, os.Remove(g.path("a.txt"))) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newRig(t)
			g.turn("one", "a.txt", "one\n")
			g.undo(1)
			change(g)
			var drift *DriftError
			if _, err := g.svc.Redo(context.Background(), agent, 1); !errors.As(err, &drift) {
				t.Errorf("redo = %v, want drift", err)
			}
		})
	}
}

// The limit on a single git command must not cut off a large restore; the
// whole operation has one.
func TestRestoreCommandsGetTheWholeBudget(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	before := g.files()
	g.turn("one", "a.txt", "one\n")
	after := g.files()
	g.svc.Runner = ExecRunner{Timeout: time.Nanosecond}
	g.undo(1)
	g.wantFiles("after undo", before)
	g.redo(1)
	g.wantFiles("after redo", after)
}

// When the files run out of time there is some left to see which are missing,
// still within the HTTP servers' write timeout.
func TestInterruptedRestoreLeavesTimeToCheck(t *testing.T) {
	t.Parallel()
	const httpWriteTimeout = 30 * time.Second
	g := newRig(t)
	g.turn("one", "a.txt", "one\n")
	var writing, checking time.Time
	start := time.Now()
	g.setIntercept(func(ctx context.Context, c Cmd) error {
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Errorf("git %s has no deadline", c.Args[0])
		}
		if c.Args[0] == "checkout-index" {
			writing = deadline
			return context.DeadlineExceeded
		}
		if !writing.IsZero() {
			checking = deadline
		}
		return nil
	})
	_, err := g.svc.Undo(context.Background(), agent, 1)
	var partial *PartialError
	if !errors.As(err, &partial) {
		t.Fatalf("err = %v, want partial", err)
	}
	if left := checking.Sub(writing); left < cancelGrace+outputGrace+time.Second {
		t.Errorf("the check gets %v after the files' deadline", left)
	}
	if latest := checking.Sub(start); latest+outputGrace >= httpWriteTimeout {
		t.Errorf("the check may end %v after the request", latest)
	}
}

// Without the ref that marks a turn undone nothing could put its files back,
// so none may be touched before it is written.
func TestUndoTouchesNothingUntilItsPreundoIsWritten(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.submit(agent, "one", "k1")
	g.write("a.txt", "one\n")
	g.write("new.txt", "new\n")
	must(t, os.Remove(g.path("b.txt")))
	g.end(agent, "Stop")
	after := g.files()
	g.setIntercept(func(_ context.Context, c Cmd) error {
		if c.Args[0] == "update-ref" {
			return errors.New("ref write failed")
		}
		return nil
	})

	_, err := g.svc.Undo(context.Background(), agent, 1)

	g.setIntercept(nil)
	var partial *PartialError
	if err == nil || errors.As(err, &partial) {
		t.Errorf("err = %v, want a failure that isn't partial", err)
	}
	g.wantFiles("after the failed undo", after)
	if g.one(agent).undone() {
		t.Error("the turn is marked undone")
	}
	g.undo(1)
}
