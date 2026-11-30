package pi

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/blackpaw-studio/leo/internal/harness"
)

var (
	_ harness.SessionMover      = Pi{}
	_ harness.Forker            = Pi{}
	_ harness.TranscriptLocator = Pi{}
)

// sessionsDir is the session store under an agent dir. leo's overlays link
// it to the user's, so sessions live in the user's agent dir.
const sessionsDir = "sessions"

// SessionRoot is the user's pi agent dir for env: $PI_CODING_AGENT_DIR, else
// $HOME/.pi/agent.
func (Pi) SessionRoot(env map[string]string) string {
	if dir := env["PI_CODING_AGENT_DIR"]; dir != "" {
		return dir
	}
	home := env["HOME"]
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".pi", "agent")
}

// sessionDirName is pi's directory name for a cwd's sessions (pi 1.7.0,
// core/session-manager.js getDefaultSessionDirPath): the resolved path
// without its leading separator, with / \ : replaced by -, between "--".
// pi resolves its process cwd, which the OS reports with symlinks resolved.
func sessionDirName(cwd string) string {
	trimmed := cwd
	if strings.HasPrefix(cwd, "/") || strings.HasPrefix(cwd, `\`) {
		trimmed = cwd[1:]
	}
	return "--" + strings.NewReplacer("/", "-", `\`, "-", ":", "-").Replace(trimmed) + "--"
}

// sessionFileID is the session id in a pi session file name
// (<timestamp>_<id>.jsonl), "" for other files.
func sessionFileID(name string) string {
	base, ok := strings.CutSuffix(name, ".jsonl")
	if !ok {
		return ""
	}
	_, id, ok := strings.Cut(base, "_")
	if !ok {
		return ""
	}
	return id
}

// SessionFiles finds each id's session file under sessions/, in any cwd's
// directory, by file name.
func (Pi) SessionFiles(root, _ string, ids []string) ([]string, error) {
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id != "" {
			want[id] = true
		}
	}
	var out []string
	err := filepath.WalkDir(filepath.Join(root, sessionsDir), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // a missing or unreadable dir has no sessions to send
		}
		if d.IsDir() || !want[sessionFileID(d.Name())] {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		out = append(out, rel)
		return nil
	})
	sort.Strings(out)
	return out, err
}

// Transcript finds id's session file under <root>/sessions.
func (p Pi) Transcript(root, workspace, id string) (string, bool) {
	rels, err := p.SessionFiles(root, workspace, []string{id})
	return filepath.Join(root, sessionsDir), err == nil && len(rels) > 0
}

// PrepareSend: a session travels as a file, so nothing is staged.
func (Pi) PrepareSend(context.Context, harness.MoveContext, string) error { return nil }

// FinishReceive re-homes a moved session under the receiving workspace's
// directory: pi resumes --session-id only from the current cwd's directory,
// and would otherwise start an empty session with that id. A copy forks
// with --fork, which pi resolves across every directory, so its source
// session stays put.
func (p Pi) FinishReceive(_ context.Context, mc harness.MoveContext, _ string) error {
	if mc.Copy {
		return nil
	}
	root := p.SessionRoot(mc.Env)
	if root == "" || mc.Workspace == "" {
		return nil
	}
	cwd, err := filepath.EvalSymlinks(mc.Workspace)
	if err != nil {
		return fmt.Errorf("pi: resolving workspace %s: %w", mc.Workspace, err)
	}
	dest := filepath.Join(root, sessionsDir, sessionDirName(cwd))
	rels, err := p.SessionFiles(root, mc.Workspace, mc.SessionIDs)
	if err != nil {
		return fmt.Errorf("pi: finding received sessions: %w", err)
	}
	for _, rel := range rels {
		src := filepath.Join(root, rel)
		if filepath.Dir(src) == dest {
			continue
		}
		if err := os.MkdirAll(dest, 0o700); err != nil {
			return fmt.Errorf("pi: %w", err)
		}
		if err := os.Rename(src, filepath.Join(dest, filepath.Base(src))); err != nil {
			return fmt.Errorf("pi: re-homing session %s: %w", rel, err)
		}
	}
	return nil
}

// ForkArgs replaces any session flag with --fork src, pinning the fork's id
// when one was issued; otherwise pi mints it and discovery records it after
// launch. Once an id is stored, the refresher swaps both for --session-id.
func (Pi) ForkArgs(args []string, src, newID string) []string {
	out := append(stripSessionArgs(args), "--fork", src)
	if newID != "" {
		out = append(out, "--session-id", newID)
	}
	return out
}
