package pi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
// directory and points its header there: pi resumes --session-id only from
// the current cwd's directory (it would otherwise start an empty session
// with that id), and reopens a session in its header's cwd. A copy forks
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
		landed := filepath.Join(dest, filepath.Base(src))
		if src != landed {
			if err := os.MkdirAll(dest, 0o700); err != nil {
				return fmt.Errorf("pi: %w", err)
			}
			if err := os.Rename(src, landed); err != nil {
				return fmt.Errorf("pi: re-homing session %s: %w", rel, err)
			}
		}
		// Rewritten after the rename, so a receive cut short in between
		// finishes on the next one.
		if err := setSessionCwd(landed, cwd); err != nil {
			return err
		}
	}
	return nil
}

// setSessionCwd points a session file's header at cwd: pi (1.7.0) reopens a
// session in its header's cwd, not where the file lives. The file is
// replaced atomically (temp file + rename), keeping its mode; entries after
// the header are copied through unchanged.
func setSessionCwd(path, cwd string) (err error) {
	f, err := os.Open(path) // #nosec G304 -- a session file leo just located in the session store
	if err != nil {
		return fmt.Errorf("pi: opening session %s: %w", path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("pi: %w", err)
	}
	r := bufio.NewReader(f)
	line, err := r.ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("pi: reading session %s: %w", path, err)
	}
	header, err := sessionHeaderWithCwd(line, cwd)
	if err != nil {
		return fmt.Errorf("pi: session %s: %w", path, err)
	}
	if header == nil {
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("pi: %w", err)
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp.Name())
		}
	}()
	if err := writeSessionCopy(tmp, header, r, info.Mode().Perm()); err != nil {
		return fmt.Errorf("pi: rewriting session %s: %w", path, err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("pi: replacing session %s: %w", path, err)
	}
	return nil
}

// sessionHeaderWithCwd is line (a session header) with its cwd set, newline
// terminated; nil when the header already names cwd.
func sessionHeaderWithCwd(line []byte, cwd string) ([]byte, error) {
	var header map[string]json.RawMessage
	if err := json.Unmarshal(line, &header); err != nil {
		return nil, fmt.Errorf("unreadable header: %w", err)
	}
	var kind, current string
	_ = json.Unmarshal(header["type"], &kind)
	if kind != "session" {
		return nil, fmt.Errorf("first line is not a session header")
	}
	_ = json.Unmarshal(header["cwd"], &current)
	if current == cwd {
		return nil, nil
	}
	raw, err := json.Marshal(cwd)
	if err != nil {
		return nil, err
	}
	header["cwd"] = raw
	out, err := json.Marshal(header)
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// writeSessionCopy writes header then the rest of r to tmp, syncs, closes
// and sets mode.
func writeSessionCopy(tmp *os.File, header []byte, r io.Reader, mode os.FileMode) error {
	_, err := tmp.Write(header)
	if err == nil {
		_, err = io.Copy(tmp, r)
	}
	if err == nil {
		err = tmp.Chmod(mode)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	return err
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
