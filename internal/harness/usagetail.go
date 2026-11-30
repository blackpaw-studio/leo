package harness

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"sync"
	"time"
)

const (
	// UsageSinceSkew widens a since filter: entries are stamped by the
	// harness's clock, since by leo's, and a turn must not fall out of an
	// invocation over a second of drift.
	UsageSinceSkew = 2 * time.Second
	// maxUsageRead bounds the bytes one Read takes of a file.
	maxUsageRead = 16 << 20
	// maxUsageEntries bounds the tails one JSONLUsage keeps. Past it the
	// cache is dropped and refolds from the start of each file on demand.
	maxUsageEntries = 256
)

// InteractiveFold folds a session record's lines into an InteractiveUsage.
type InteractiveFold interface {
	AddLine([]byte)
	Result() InteractiveUsage
}

// LineTime reads the time a record line is stamped with; false when it
// carries none (such lines are always folded).
type LineTime func(line []byte) (time.Time, bool)

// JSONLUsage folds append-only JSONL session records incrementally: each
// (file, since) pair keeps its fold and how far into the file it has read, so
// a poll costs only what was appended. Safe for concurrent use.
type JSONLUsage struct {
	fsys fs.FS

	mu      sync.Mutex
	entries map[usageKey]*usageEntry
}

type usageKey struct {
	name  string
	since int64
}

type usageEntry struct {
	fold   InteractiveFold
	offset int64
}

// NewJSONLUsage reads names from fsys; production passes os.DirFS("/") and
// absolute paths without their leading slash.
func NewJSONLUsage(fsys fs.FS) *JSONLUsage {
	return &JSONLUsage{fsys: fsys, entries: map[usageKey]*usageEntry{}}
}

// Read folds name's lines stamped at or after since (less UsageSinceSkew;
// the zero time takes every line) and returns the fold's result.
func (j *JSONLUsage) Read(name string, since time.Time, newFold func() InteractiveFold, tsOf LineTime) (InteractiveUsage, error) {
	f, err := j.fsys.Open(name)
	if err != nil {
		return InteractiveUsage{}, fmt.Errorf("opening usage record: %w", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return InteractiveUsage{}, fmt.Errorf("statting usage record: %w", err)
	}

	j.mu.Lock()
	defer j.mu.Unlock()
	key := usageKey{name: name}
	if !since.IsZero() {
		key.since = since.UnixNano()
	}
	e := j.entries[key]
	if e == nil || info.Size() < e.offset {
		if len(j.entries) >= maxUsageEntries {
			clear(j.entries)
		}
		e = &usageEntry{fold: newFold()}
		j.entries[key] = e
	}
	if info.Size() > e.offset {
		if err := e.advance(f, info.Size(), foldFilter(since, tsOf)); err != nil {
			return InteractiveUsage{}, err
		}
	}
	return e.fold.Result(), nil
}

// foldFilter reports whether a line belongs to the since window.
func foldFilter(since time.Time, tsOf LineTime) func([]byte) bool {
	if since.IsZero() || tsOf == nil {
		return func([]byte) bool { return true }
	}
	cutoff := since.Add(-UsageSinceSkew)
	return func(line []byte) bool {
		ts, ok := tsOf(line)
		return !ok || !ts.Before(cutoff)
	}
}

// advance folds the complete lines between the entry's offset and size.
func (e *usageEntry) advance(f fs.File, size int64, keep func([]byte) bool) error {
	if err := seekTo(f, e.offset); err != nil {
		return err
	}
	buf, err := io.ReadAll(io.LimitReader(f, min(maxUsageRead, size-e.offset)))
	if err != nil {
		return fmt.Errorf("reading usage record: %w", err)
	}
	end := bytes.LastIndexByte(buf, '\n') + 1
	if end == 0 {
		// No complete line. A line past the cap would stall the tail for
		// good, so it is dropped; a short one is simply still being written.
		if len(buf) >= maxUsageRead {
			e.offset += int64(len(buf))
		}
		return nil
	}
	for _, line := range bytes.Split(buf[:end-1], []byte{'\n'}) {
		if len(line) > 0 && keep(line) {
			e.fold.AddLine(line)
		}
	}
	e.offset += int64(end)
	return nil
}

// seekTo positions f at offset: a seek when the file supports one, else a
// read-and-discard.
func seekTo(f fs.File, offset int64) error {
	if offset == 0 {
		return nil
	}
	if s, ok := f.(io.Seeker); ok {
		if _, err := s.Seek(offset, io.SeekStart); err != nil {
			return fmt.Errorf("seeking usage record: %w", err)
		}
		return nil
	}
	if _, err := io.CopyN(io.Discard, f, offset); err != nil {
		return fmt.Errorf("skipping usage record: %w", err)
	}
	return nil
}
