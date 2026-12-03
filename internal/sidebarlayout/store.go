// Package sidebarlayout stores a machine's sidebar sections: named groups of
// its agents the apps show instead of one flat Pinned list. One layout per
// daemon, shared by every app that talks to it, with a revision for
// optimistic concurrency (docs/specs/2026-12-01-sidebar-layout.md).
package sidebarlayout

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/blackpaw-studio/leo/internal/observe"
)

// Section is one named group of agents; see observe.SidebarSection.
type Section = observe.SidebarSection

// Layout is the whole stored layout. Rev is 0 until the first write and
// grows by exactly 1 with every stored change.
type Layout struct {
	Rev      int       `json:"rev"`
	Sections []Section `json:"sections"`
}

// ConflictError is a Put whose base revision is stale; Current is what is
// stored now.
type ConflictError struct{ Current Layout }

func (e *ConflictError) Error() string { return "stale base_rev" }

// Store holds the layout in memory and in <home>/state/sidebar_layout.json,
// and announces every change on the observe bus. Safe for concurrent use.
type Store struct {
	path string
	pub  observe.Publisher

	// mu serializes every read and write, and covers the publish, so events
	// leave in revision order.
	mu     sync.Mutex
	layout Layout
}

// Open loads the layout under homePath. A missing file is the empty layout at
// revision 0; an unreadable one is an error rather than silent data loss.
// pub may be nil.
func Open(homePath string, pub observe.Publisher) (*Store, error) {
	s := &Store{path: filepath.Join(homePath, "state", "sidebar_layout.json"), pub: pub, layout: Layout{Sections: []Section{}}}
	data, err := os.ReadFile(s.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return s, nil
	case err != nil:
		return nil, fmt.Errorf("reading sidebar layout: %w", err)
	}
	var stored Layout
	if err := json.Unmarshal(data, &stored); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", s.path, err)
	}
	s.layout = normalize(stored)
	return s, nil
}

// Get returns a copy of the stored layout.
func (s *Store) Get() Layout {
	s.mu.Lock()
	defer s.mu.Unlock()
	return clone(s.layout)
}

// Put replaces the sections when baseRev is the stored revision, returning
// the layout as stored (names trimmed). A section whose Sort is empty keeps
// the stored sort of the section with the same id (case-insensitive), or
// becomes manual when the id is new, so an older client that never sends
// sort cannot reset it. styleGiven, aligned by index with sections (nil or
// short means false), says which sections sent a style, since "" is a valid
// explicit value that clears it. A section that did not send one (and has none
// set) keeps the stored style of the same id when its density is unchanged,
// and is "" otherwise. A stale baseRev is a *ConflictError
// carrying the current layout and an invalid layout a *ValidationError;
// neither changes anything.
func (s *Store) Put(baseRev int, sections []Section, styleGiven []bool) (Layout, error) {
	if err := Validate(sections); err != nil {
		return Layout{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if baseRev != s.layout.Rev {
		return Layout{}, &ConflictError{Current: clone(s.layout)}
	}
	// Fill before clone: clone's normalize would turn an unset sort into
	// manual and lose the stored one.
	filled := slices.Clone(sections)
	fillUnsetSorts(filled, s.layout.Sections)
	fillUnsetStyles(filled, styleGiven, s.layout.Sections)
	next := clone(Layout{Sections: filled})
	for i := range next.Sections {
		next.Sections[i].Name = strings.TrimSpace(next.Sections[i].Name)
	}
	return s.commitLocked(next)
}

// fillUnsetSorts gives every section with an empty Sort its stored sort, or
// manual for an id not in stored.
func fillUnsetSorts(sections, stored []Section) {
	byID := make(map[string]string, len(stored))
	for _, st := range stored {
		byID[strings.ToLower(st.ID)] = st.Sort
	}
	for i := range sections {
		if sections[i].Sort != "" {
			continue
		}
		sections[i].Sort = SortManual
		if prev, ok := byID[strings.ToLower(sections[i].ID)]; ok && prev != "" {
			sections[i].Sort = prev
		}
	}
}

// fillUnsetStyles keeps the stored style for each section that did not send
// one, unless its id is new or its density changed (a style belongs to a
// density), in which case it is cleared.
func fillUnsetStyles(sections []Section, given []bool, stored []Section) {
	byID := make(map[string]Section, len(stored))
	for _, st := range stored {
		byID[strings.ToLower(st.ID)] = st
	}
	for i := range sections {
		if sections[i].Style != "" || (i < len(given) && given[i]) {
			continue
		}
		if prev, ok := byID[strings.ToLower(sections[i].ID)]; ok && prev.Density == sections[i].Density {
			sections[i].Style = prev.Style
		}
	}
}

// RemoveAgent takes name out of whichever section holds it, as a stored
// change. An agent in no section changes nothing and publishes nothing.
func (s *Store) RemoveAgent(name string) error {
	return s.editAgent(name, func(agents []string, i int) []string {
		return slices.Delete(agents, i, i+1)
	})
}

// RenameAgent renames an agent inside its section, keeping its position, so
// a renamed agent stays where the user put it. An agent in no section changes
// nothing. A stale entry already under the new name is dropped first so the
// agent stays in at most one place.
func (s *Store) RenameAgent(oldName, newName string) error {
	if oldName == newName {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := clone(s.layout)
	found := false
	for i := range next.Sections {
		agents := next.Sections[i].Agents
		if j := slices.Index(agents, newName); j >= 0 {
			next.Sections[i].Agents = slices.Delete(agents, j, j+1)
		}
	}
	for i := range next.Sections {
		if j := slices.Index(next.Sections[i].Agents, oldName); j >= 0 {
			next.Sections[i].Agents[j] = newName
			found = true
		}
	}
	if !found {
		return nil
	}
	_, err := s.commitLocked(next)
	return err
}

func (s *Store) editAgent(name string, edit func(agents []string, i int) []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := clone(s.layout)
	changed := false
	for i := range next.Sections {
		if j := slices.Index(next.Sections[i].Agents, name); j >= 0 {
			next.Sections[i].Agents = edit(next.Sections[i].Agents, j)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	_, err := s.commitLocked(next)
	return err
}

// commitLocked stores next at the following revision, then publishes it.
// Nothing changes in memory or on the bus if the write fails.
func (s *Store) commitLocked(next Layout) (Layout, error) {
	next.Rev = s.layout.Rev + 1
	data, err := json.Marshal(next)
	if err != nil {
		return Layout{}, fmt.Errorf("encoding sidebar layout: %w", err)
	}
	if err := writeFileAtomic(s.path, data); err != nil {
		return Layout{}, fmt.Errorf("saving sidebar layout: %w", err)
	}
	s.layout = next
	if s.pub != nil {
		out := clone(next)
		s.pub.Publish(observe.Event{
			Type:    observe.EventSidebarLayoutChanged,
			Payload: &observe.SidebarLayoutChangedPayload{Rev: out.Rev, Sections: out.Sections},
		})
	}
	return clone(next), nil
}

// normalize makes every section's agents a non-nil slice and the sections
// list non-nil, so the layout always encodes as arrays, never null, and reads
// a missing sort as manual.
func normalize(l Layout) Layout {
	if l.Sections == nil {
		l.Sections = []Section{}
	}
	for i := range l.Sections {
		if l.Sections[i].Agents == nil {
			l.Sections[i].Agents = []string{}
		}
		if l.Sections[i].Sort == "" {
			l.Sections[i].Sort = SortManual
		}
	}
	return l
}

// clone deep-copies l, so callers and the store never share a slice.
func clone(l Layout) Layout {
	out := Layout{Rev: l.Rev, Sections: make([]Section, len(l.Sections))}
	for i, sec := range l.Sections {
		sec.Agents = slices.Clone(sec.Agents)
		out.Sections[i] = sec
	}
	return normalize(out)
}

// writeFileAtomic writes data to path through a temp file, fsync and rename,
// mode 0600, so a crash leaves the previous file intact.
func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".sidebar_layout-*.tmp") // created 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // gone after a successful rename
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
