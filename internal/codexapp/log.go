package codexapp

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// A launch's app-server writes to a log of its own. It is not one of the
// launch's files: it has to outlive them, to say why a launch that is already
// gone failed. Opening a new one bounds how many are left.
const (
	logDirName = "logs"
	logExt     = ".log"
	// keptLogs is how many logs stay once their launches are gone, the newest
	// one being opened included. Live launches always keep theirs.
	keptLogs = 10
)

// LogPath is the file the launch's app-server logs to.
func (l Launch) LogPath() string {
	return filepath.Join(l.Dir, logDirName, l.ID+logExt)
}

// OpenLog creates the launch's log, private (0600, in a 0700 directory) and in
// append mode. PruneLogs then bounds how many there are.
func (l Launch) OpenLog() (*os.File, error) {
	if err := l.validate(); err != nil {
		return nil, err
	}
	dir := filepath.Dir(l.LogPath())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("codexapp: log dir: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil { // #nosec G302 -- a directory needs the owner execute bit
		return nil, fmt.Errorf("codexapp: log dir: %w", err)
	}
	// Read too, for TrimLog.
	f, err := os.OpenFile(l.LogPath(), os.O_CREATE|os.O_APPEND|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("codexapp: log: %w", err)
	}
	return f, nil
}

// PruneLogs removes the oldest logs of launches that are gone, leaving room for
// this launch's among keptLogs.
func (l Launch) PruneLogs() error {
	if err := l.validate(); err != nil {
		return err
	}
	entries, err := os.ReadDir(filepath.Dir(l.LogPath()))
	if err != nil {
		return fmt.Errorf("codexapp: prune logs: %w", err)
	}
	type deadLog struct {
		path    string
		written time.Time
	}
	var dead []deadLog
	for _, e := range entries {
		id, isLog := strings.CutSuffix(e.Name(), logExt)
		other := Launch{Dir: l.Dir, ID: id}
		if !isLog || id == l.ID || other.validate() != nil {
			continue
		}
		if _, err := os.Stat(other.LockPath()); !errors.Is(err, fs.ErrNotExist) {
			continue // it may still be running
		}
		info, err := e.Info()
		if err != nil {
			continue // already gone
		}
		dead = append(dead, deadLog{path: other.LogPath(), written: info.ModTime()})
	}
	slices.SortFunc(dead, func(a, b deadLog) int { return b.written.Compare(a.written) })
	var errs []error
	for _, old := range dead[min(len(dead), keptLogs-1):] {
		if err := os.Remove(old.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("codexapp: prune logs: %w", err))
		}
	}
	return errors.Join(errs...)
}

// TrimLog cuts a log that has grown past limit back to its last half of it.
// f must be in append mode, as must every other writer of the file. Lines
// written while it runs may be lost.
func TrimLog(f *os.File, limit int64) error {
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("codexapp: trim log: %w", err)
	}
	if info.Size() <= limit {
		return nil
	}
	tail := make([]byte, limit/2)
	if _, err := f.ReadAt(tail, info.Size()-int64(len(tail))); err != nil {
		return fmt.Errorf("codexapp: trim log: %w", err)
	}
	if err := f.Truncate(0); err != nil {
		return fmt.Errorf("codexapp: trim log: %w", err)
	}
	if _, err := f.Write(tail); err != nil {
		return fmt.Errorf("codexapp: trim log: %w", err)
	}
	return nil
}
