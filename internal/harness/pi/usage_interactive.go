package pi

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"
	"time"

	"github.com/blackpaw-studio/leo/internal/harness"
)

var _ harness.InteractiveUsageReader = Pi{}

// defaultUsageReader serves the daemon: every poll and dispatch shares one
// tail cache over the real filesystem.
var defaultUsageReader = newUsageReader(os.DirFS("/"))

// InteractiveUsage reads the session file pi writes for an interactive
// session (<agent dir>/sessions/<cwd>/<time>_<id>.jsonl).
func (Pi) InteractiveUsage(ctx context.Context, ref harness.UsageRef, since time.Time) (harness.InteractiveUsage, error) {
	return defaultUsageReader.InteractiveUsage(ctx, ref, since)
}

type usageReader struct {
	fsys fs.FS
	tail *harness.JSONLUsage
}

func newUsageReader(fsys fs.FS) *usageReader {
	return &usageReader{fsys: fsys, tail: harness.NewJSONLUsage(fsys)}
}

func (r *usageReader) InteractiveUsage(ctx context.Context, ref harness.UsageRef, since time.Time) (harness.InteractiveUsage, error) {
	if err := ctx.Err(); err != nil {
		return harness.InteractiveUsage{}, err
	}
	if !sessionIDPattern.MatchString(ref.SessionID) {
		return harness.InteractiveUsage{}, fmt.Errorf("pi: %q is not a session id", ref.SessionID)
	}
	root := ref.AgentDir
	if root == "" {
		root = Pi{}.SessionRoot(ref.Env)
	}
	if root == "" {
		return harness.InteractiveUsage{}, fmt.Errorf("pi: no agent dir to look for session %s in", ref.SessionID)
	}
	name, err := r.sessionFile(strings.TrimPrefix(root, "/"), ref.SessionID)
	if err != nil {
		return harness.InteractiveUsage{}, err
	}
	return r.tail.Read(name, since, newInteractiveFold, entryTime)
}

// sessionFile finds the file of session id under root's sessions dir. pi
// names the directory after the session's cwd, which can have changed since
// (a moved agent), so every cwd directory is searched.
func (r *usageReader) sessionFile(root, id string) (string, error) {
	sessions := path.Join(root, sessionsDir)
	dirs, err := fs.ReadDir(r.fsys, sessions)
	if err != nil {
		return "", fmt.Errorf("pi: listing sessions: %w", err)
	}
	suffix := "_" + id + ".jsonl"
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		files, err := fs.ReadDir(r.fsys, path.Join(sessions, d.Name()))
		if err != nil {
			continue
		}
		for _, f := range files {
			if strings.HasSuffix(f.Name(), suffix) {
				return path.Join(sessions, d.Name(), f.Name()), nil
			}
		}
	}
	return "", fmt.Errorf("pi: session %s has no file yet: %w", id, fs.ErrNotExist)
}

// entryTime is a session file entry's own timestamp (ISO 8601).
func entryTime(line []byte) (time.Time, bool) {
	var e struct {
		Timestamp string `json:"timestamp"`
	}
	if json.Unmarshal(line, &e) != nil || e.Timestamp == "" {
		return time.Time{}, false
	}
	ts, err := time.Parse(time.RFC3339Nano, e.Timestamp)
	return ts, err == nil
}

// interactiveFold is the usage accumulator plus what only a reader wants: the
// model and input size of the last assistant message.
type interactiveFold struct {
	acc   harness.UsageAccumulator
	model string
	last  *int64
}

func newInteractiveFold() harness.InteractiveFold {
	return &interactiveFold{acc: Pi{}.NewUsageAccumulator()}
}

func (f *interactiveFold) AddLine(line []byte) {
	f.acc.AddLine(line)
	msg, ok := assistantOf(line)
	if !ok {
		return
	}
	if msg.Model != "" {
		f.model = msg.Model
	}
	if msg.Usage != nil {
		if input, ok := sumTokens(msg.Usage.Input, msg.Usage.CacheRead, msg.Usage.CacheWrite); ok && input != nil {
			f.last = input
		}
	}
}

func (f *interactiveFold) Result() harness.InteractiveUsage {
	return harness.InteractiveUsage{Usage: f.acc.Usage(), Model: f.model, LastInputTokens: f.last}
}
