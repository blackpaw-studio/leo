// Package procreap terminates processes whose executable lives inside a
// directory, so a released dispatch worktree leaves nothing running from it.
package procreap

import (
	"os"
	"path/filepath"
	"strings"
)

// deletedSuffix is what linux appends to /proc/<pid>/exe once the file is gone.
const deletedSuffix = " (deleted)"

// Proc is one running process and the path of its executable.
type Proc struct {
	PID int
	Exe string
}

// Lister enumerates the running processes with a readable executable path.
type Lister interface {
	List() ([]Proc, error)
}

// Roots returns the paths under which an executable counts as inside
// worktree: its cleaned absolute path and its resolved form. A worktree that
// is already gone resolves through its nearest existing ancestor, so the
// roots still match what the OS reports for processes started from it.
func Roots(worktree string) []string {
	abs, err := filepath.Abs(worktree)
	if err != nil || abs == "" {
		return nil
	}
	return dedupe([]string{filepath.Clean(abs), resolveNearest(abs)})
}

// Matches reports whether exe, or the path it resolves to, is root or lies
// under one of roots. The path-separator boundary keeps /wt/run-1 from
// matching /wt/run-10.
func Matches(exe string, roots []string) bool {
	exe = strings.TrimSuffix(exe, deletedSuffix)
	if exe == "" || len(roots) == 0 {
		return false
	}
	for _, candidate := range dedupe([]string{filepath.Clean(exe), resolveNearest(exe)}) {
		for _, root := range roots {
			if candidate == root || strings.HasPrefix(candidate, root+string(filepath.Separator)) {
				return true
			}
		}
	}
	return false
}

// resolveNearest resolves symlinks in path. When path does not exist it
// resolves the nearest existing ancestor and rejoins the remaining
// components.
func resolveNearest(path string) string {
	path = filepath.Clean(path)
	var rest []string
	for cur := path; ; {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(append([]string{resolved}, rest...)...)
		}
		if _, err := os.Lstat(cur); err == nil {
			// Exists but cannot be resolved (a dangling link, say): keep it as is.
			return path
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return path
		}
		rest = append([]string{filepath.Base(cur)}, rest...)
		cur = parent
	}
}

func dedupe(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		seen := false
		for _, q := range out {
			seen = seen || p == q
		}
		if !seen {
			out = append(out, p)
		}
	}
	return out
}
