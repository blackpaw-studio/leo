package procreap

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMatches(t *testing.T) {
	roots := []string{"/wt/run-1"}
	tests := []struct {
		name string
		exe  string
		want bool
	}{
		{"the root itself", "/wt/run-1", true},
		{"a file inside", "/wt/run-1/build/app", true},
		{"a sibling sharing the prefix", "/wt/run-10/app", false},
		{"outside entirely", "/usr/bin/tmux", false},
		{"a deleted exe inside", "/wt/run-1/build/app (deleted)", true},
		{"a deleted sibling", "/wt/run-10/app (deleted)", false},
		{"empty", "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Matches(tc.exe, roots); got != tc.want {
				t.Fatalf("Matches(%q) = %v, want %v", tc.exe, got, tc.want)
			}
		})
	}
}

func TestMatchesResolvesSymlinks(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.MkdirAll(filepath.Join(real, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(real, "bin", "app")
	if err := os.WriteFile(exe, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	// The OS reports the canonical path of a running executable.
	exe, err := filepath.EvalSymlinks(exe)
	if err != nil {
		t.Fatal(err)
	}
	// A worktree named through the symlink still matches an exe reported by
	// its real path (macOS /var vs /private/var). The OS reports real exe
	// paths, so an exe spelled through a symlink is deliberately not resolved.
	if !Matches(exe, Roots(link)) {
		t.Fatalf("exe %s should match root named via symlink %s", exe, link)
	}
	if Matches(filepath.Join(base, "other", "app"), Roots(link)) {
		t.Fatalf("an exe outside the worktree must not match")
	}
}

func TestRootsOfRemovedWorktreeUseNearestExistingAncestor(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(link, "worktrees", "run-1") // never created
	roots := Roots(gone)
	realExe := filepath.Join(real, "worktrees", "run-1", "app") + " (deleted)"
	if !Matches(realExe, roots) {
		t.Fatalf("roots %v should match deleted exe %q via the resolved ancestor", roots, realExe)
	}
	if Matches(filepath.Join(real, "worktrees", "run-10", "app"), roots) {
		t.Fatalf("sibling must not match")
	}
}

func TestMatchesDoesNotResolveCanonicalExes(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(base, "wt", "run-1", "app")
	outside := filepath.Join(base, "other", "app")
	for _, p := range []string{inside, outside} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	roots := Roots(filepath.Join(base, "wt", "run-1"))

	var resolved []string
	prev := evalSymlinks
	evalSymlinks = func(path string) (string, error) {
		resolved = append(resolved, path)
		return prev(path)
	}
	t.Cleanup(func() { evalSymlinks = prev })

	if !Matches(inside, roots) || Matches(outside, roots) {
		t.Fatal("canonical exes matched wrongly")
	}
	if len(resolved) != 0 {
		t.Fatalf("EvalSymlinks called for canonical exes: %v", resolved)
	}
}

func TestMatchesResolvesDeletedAndMissingExes(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(base, link); err != nil {
		t.Fatal(err)
	}
	roots := Roots(filepath.Join(base, "wt"))
	missing := filepath.Join(link, "wt", "app") // spelled via the symlink, never created

	if !Matches(missing, roots) || !Matches(missing+" (deleted)", roots) {
		t.Fatal("a missing or deleted exe spelled through a symlink should resolve and match")
	}
}
