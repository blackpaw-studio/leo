package turns

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/git/gittest"
)

func (g *rig) diff(seq int) TurnDiff {
	g.t.Helper()
	d, err := g.svc.Diff(context.Background(), agent, seq)
	if err != nil {
		g.t.Fatal(err)
	}
	return d
}

func (g *rig) list() List {
	g.t.Helper()
	l, err := g.svc.List(context.Background(), agent)
	if err != nil {
		g.t.Fatal(err)
	}
	return l
}

func must(t *testing.T, errs ...error) {
	t.Helper()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
}

func TestDiffReportsEveryStatus(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	long := strings.Repeat("a line that stays the same\n", 20)
	g.write("old name.txt", long)
	g.write("mode.sh", "x\n")
	g.write("kind", "a file\n")
	g.write("bin", "a\x00b")

	g.submit(agent, "one", "k1")
	path := func(name string) string { return filepath.Join(g.dir, name) }
	g.write("a.txt", "a2\nmore\n")
	g.write("new.txt", "new\n")
	g.write("bin", "a\x00c")
	must(t,
		os.Remove(path("b.txt")),
		os.Rename(path("old name.txt"), path("new name.txt")),
		os.Chmod(path("mode.sh"), 0o755),
		os.Remove(path("kind")), os.Symlink("a.txt", path("kind")),
	)
	g.end(agent, "Stop")

	d := g.diff(1)

	var got []string
	for _, f := range d.Files {
		got = append(got, fmt.Sprintf("%s %s<%s +%d -%d bin=%v %s>%s", f.Status, f.Path, f.OldPath, f.Additions, f.Deletions, f.Binary, f.OldMode, f.NewMode))
		if !strings.HasPrefix(f.Patch, "diff --git ") || f.Truncated {
			t.Errorf("%s: patch = %q truncated=%v", f.Path, f.Patch, f.Truncated)
		}
	}
	slices.Sort(got)
	want := []string{
		"added new.txt< +1 -0 bin=false 000000>100644",
		"deleted b.txt< +0 -1 bin=false 100644>000000",
		"modified a.txt< +2 -1 bin=false 100644>100644",
		"modified bin< +0 -0 bin=true 100644>100644",
		"modified mode.sh< +0 -0 bin=false 100644>100755",
		"renamed new name.txt<old name.txt +0 -0 bin=false 100644>100644",
		"type_changed kind< +1 -1 bin=false 100644>120000",
	}
	if !slices.Equal(got, want) {
		t.Errorf("files:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, f := range d.Files {
		if f.Path == "kind" && (!strings.Contains(f.Patch, "deleted file mode 100644") || !strings.Contains(f.Patch, "new file mode 120000")) {
			t.Errorf("a type change shows both sides, got:\n%s", f.Patch)
		}
		if f.Path == "a.txt" && !strings.HasSuffix(f.Patch, "@@ -1 +1,2 @@\n-a\n+a2\n+more\n") {
			t.Errorf("a.txt patch = %q", f.Patch)
		}
	}
	r := g.one(agent)
	if d.Seq != 1 || d.BaselineCommit != r.base.commit || d.EndCommit != r.end.commit || d.Truncated {
		t.Errorf("diff = %d %s..%s truncated=%v", d.Seq, d.BaselineCommit, d.EndCommit, d.Truncated)
	}
}

func TestDiffKeepsOddFilesApart(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	content := map[string]string{
		"line\nbreak":  "one\n",
		`quo"te`:       "two\n",
		"naïve.txt":    "three\n",
		"-dash":        "four\n",
		"contents.txt": "diff --git a/a.txt b/a.txt\n:100644\n",
	}
	g.submit(agent, "one", "k1")
	for name, text := range content {
		g.write(name, text)
	}
	g.end(agent, "Stop")

	d := g.diff(1)

	if len(d.Files) != len(content) {
		t.Fatalf("got %d files, want %d", len(d.Files), len(content))
	}
	for _, f := range d.Files {
		want := "+" + strings.ReplaceAll(strings.TrimSuffix(content[f.Path], "\n"), "\n", "\n+") + "\n"
		if content[f.Path] == "" || !strings.HasSuffix(f.Patch, want) || strings.Count(f.Patch, "\ndiff --git") != 0 {
			t.Errorf("%q: patch = %q, want it to end %q", f.Path, f.Patch, want)
		}
	}
}

func TestDiffCaps(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	lines := strings.Repeat("0123456789\n", 100)
	g.submit(agent, "one", "k1")
	g.write("1.txt", lines)
	g.write("2.txt", "small\n")
	g.write("3.txt", strings.Repeat("x", 5000)) // one line longer than any cap
	g.write("4.txt", lines)
	g.write("5.txt", lines)
	g.end(agent, "Stop")
	const perFile, total = 600, 1100
	g.svc.limits = diffLimits{file: perFile, total: total}

	d := g.diff(1)

	sum := 0
	var truncated []string
	for _, f := range d.Files {
		sum += len(f.Patch)
		if len(f.Patch) > perFile {
			t.Errorf("%s: patch is %d bytes, over the cap", f.Path, len(f.Patch))
		}
		if f.Patch != "" && !strings.HasSuffix(f.Patch, "\n") {
			t.Errorf("%s: patch cut inside a line: %q", f.Path, f.Patch)
		}
		if f.Truncated {
			truncated = append(truncated, f.Path)
		}
		if f.Additions == 0 {
			t.Errorf("%s: counts lost", f.Path)
		}
	}
	if sum > total || !d.Truncated {
		t.Errorf("patches total %d (truncated=%v), want at most %d", sum, d.Truncated, total)
	}
	if want := []string{"1.txt", "3.txt", "4.txt", "5.txt"}; !slices.Equal(truncated, want) {
		t.Errorf("truncated = %v, want %v", truncated, want)
	}
	if last := d.Files[len(d.Files)-1]; last.Patch != "" {
		t.Errorf("a file past the total has patch %q", last.Patch)
	}
}

func TestDiffErrors(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.submit(agent, "one", "k1")
	g.agents["pi"] = AgentInfo{Workspace: g.dir, Harness: "pi", Enabled: true}
	for _, tc := range []struct {
		name  string
		agent string
		seq   int
		want  error
	}{
		{"running turn", agent, 1, ErrRunning},
		{"unknown turn", agent, 2, ErrNotFound},
		{"unknown agent", "nobody", 1, ErrNotFound},
	} {
		if _, err := g.svc.Diff(context.Background(), tc.agent, tc.seq); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
	var unsupported *UnsupportedError
	if _, err := g.svc.Diff(context.Background(), "pi", 1); !errors.As(err, &unsupported) {
		t.Errorf("unsupported agent: err = %v", err)
	}
}

func TestListTurns(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	if l := g.list(); !l.Supported || l.Root != g.dir || l.Turns == nil || len(l.Turns) != 0 {
		t.Fatalf("list before any turn = %+v, want supported with an empty array", l)
	}
	g.submit(agent, "first", "k1")
	g.write("a.txt", "a2\nmore\n")
	g.write("new.txt", "new\n")
	g.end(agent, "Stop")
	g.submit(agent, "second", "k2")
	g.write("b.txt", "running\n")

	l := g.list()

	if len(l.Turns) != 2 {
		t.Fatalf("got %d turns, want 2", len(l.Turns))
	}
	running, first := l.Turns[0], l.Turns[1]
	refs := g.history(agent)
	if running.Seq != 2 || running.Outcome != OutcomeRunning || running.EndCommit != "" || running.EndedAt != nil ||
		running.FilesChanged != 0 || running.Undoable || running.Shared || running.BaselineCommit != refs[1].base.commit {
		t.Errorf("running turn = %+v", running)
	}
	if first.Seq != 1 || first.PromptPreview != "first" || first.Outcome != OutcomeCompleted || first.Baseline != BaselinePrompt ||
		first.FilesChanged != 2 || first.Additions != 3 || first.Deletions != 1 || first.EndedAt == nil ||
		first.EndCommit != refs[0].end.commit || first.Undoable {
		t.Errorf("first turn = %+v", first)
	}
	g.end(agent, "Stop")
	if l = g.list(); !l.Turns[0].Undoable || l.Turns[1].Undoable {
		t.Errorf("undoable = %v, %v, want only the newest", l.Turns[0].Undoable, l.Turns[1].Undoable)
	}
}

func TestListIsCappedWhileATurnRuns(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	r := mustOpen(t, g.dir)
	for seq := 1; seq <= maxTurns; seq++ {
		writeTurn(t, r, agent, seq)
	}
	g.submit(agent, "eleven", "k")
	if l := g.list(); len(l.Turns) != maxTurns || l.Turns[0].Seq != maxTurns+1 {
		t.Errorf("listed %d turns from %d, want 10 from 11", len(l.Turns), l.Turns[0].Seq)
	}
}

func TestListUnsupported(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	empty := t.TempDir()
	gittest.Run(t, empty, "init", "-q")
	for _, tc := range []struct {
		info AgentInfo
		want Reason
	}{
		{AgentInfo{Workspace: g.dir, Harness: "agy", Enabled: true}, ReasonHarness},
		{AgentInfo{Workspace: g.dir, Harness: "codex"}, ReasonDisabled},
		{AgentInfo{Workspace: t.TempDir(), Harness: "claude", Enabled: true}, ReasonNotGit},
		{AgentInfo{Workspace: empty, Harness: "opencode", Enabled: true}, ReasonNoCommits},
	} {
		g.agents[agent] = tc.info
		if l := g.list(); l.Supported || l.Reason != tc.want || l.Turns == nil {
			t.Errorf("%s: list = %+v", tc.want, l)
		}
	}
	if _, err := g.svc.List(context.Background(), "nobody"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown agent: err = %v", err)
	}
}
