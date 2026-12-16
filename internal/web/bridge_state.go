package web

import (
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/blackpaw-studio/leo/internal/agentstore"
	"github.com/blackpaw-studio/leo/internal/bridge"
	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/leomcp"
)

// delegationStateFromConfig is the delegation policy bridged agents get:
// the section the mod adds to the system prompt while delegation is on, and
// the native agents it hides then. profile is the agent's delegation profile
// ("" for the active one).
func delegationStateFromConfig(cfg *config.Config, profile string) bridge.DelegationState {
	section := leomcp.DelegationSection(cfg, profile)
	if section == "" {
		return bridge.DelegationState{HideAgents: []string{}}
	}
	return bridge.DelegationState{Enabled: true, Section: section, HideAgents: cfg.Delegation.HiddenNativeAgents()}
}

// delegationSource serves each agent's delegation policy, rereading its inputs
// only when their files change: the state pusher asks every second per
// connected agent. The config (leo.yaml) and the agent -> template map (the
// agent store) are cached in an immutable snapshot, each reloaded on its own
// file's change; no lookup reads the agent store or config per call. A failed
// reload keeps the last policy. States are built once per delegation profile.
type delegationSource struct {
	path string
	load func() (*config.Config, error)
	// loadAgents maps each agent name to its template, read from the agent
	// store; nil means no agent has a template.
	loadAgents func(cfg *config.Config) map[string]string

	// refreshMu serializes refreshes, the only place files are read. snap is
	// replaced whole, never mutated, so lookups need no lock beyond it.
	refreshMu sync.Mutex
	snap      *delegationSnapshot
}

// delegationSnapshot is one consistent view of the inputs to delegation state.
type delegationSnapshot struct {
	cfg        *config.Config
	templates  map[string]string // agent -> template
	cfgPrint   []fileStamp
	agentPrint fileStamp

	// states memoizes the state per delegation profile. It is shared by the
	// snapshots built from one config, since only the agent map differs.
	states *stateMemo
}

// stateMemo is a CPU-only memo; its lock is never held across I/O.
type stateMemo struct {
	mu sync.Mutex
	m  map[string]bridge.DelegationState
}

func newStateMemo() *stateMemo { return &stateMemo{m: map[string]bridge.DelegationState{}} }

// fileStamp identifies one version of a file; a missing file has a stamp too.
type fileStamp struct {
	path    string
	modTime time.Time
	size    int64
	exists  bool
}

func stampOf(path string) fileStamp {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{path: path}
	}
	return fileStamp{path: path, modTime: info.ModTime(), size: info.Size(), exists: true}
}

func stampsOf(paths []string) []fileStamp {
	stamps := make([]fileStamp, len(paths))
	for i, p := range paths {
		stamps[i] = stampOf(p)
	}
	return stamps
}

// ForAgent returns the delegation policy for the named agent: the one for its
// template's delegation profile, or the default profile for an unknown agent.
func (d *delegationSource) ForAgent(agent string) bridge.DelegationState {
	snap := d.refresh()
	if snap.cfg == nil {
		return bridge.DelegationState{}
	}
	profile := ""
	if agent != "" {
		profile = snap.cfg.TemplateDelegationProfile(snap.templates[agent])
	}
	return snap.state(profile)
}

// state is the memoized delegation state for profile.
func (s *delegationSnapshot) state(profile string) bridge.DelegationState {
	s.states.mu.Lock()
	defer s.states.mu.Unlock()
	if st, ok := s.states.m[profile]; ok {
		return st
	}
	st := delegationStateFromConfig(s.cfg, profile)
	s.states.m[profile] = st
	return st
}

// agentTemplatesFromStore maps each stored agent to its template. Live agents
// are always in the store, which is where List takes their template from too.
func agentTemplatesFromStore(cfg *config.Config) map[string]string {
	records, err := agentstore.Load(agentstore.FilePath(cfg.HomePath))
	if err != nil {
		fmt.Fprintf(os.Stderr, "bridge: reading agent store for delegation: %v\n", err)
		return nil
	}
	templates := make(map[string]string, len(records))
	for name, rec := range records {
		templates[name] = rec.Template
	}
	return templates
}

// refresh returns the current snapshot, rebuilding the parts whose files
// changed since the last one.
func (d *delegationSource) refresh() *delegationSnapshot {
	d.refreshMu.Lock()
	defer d.refreshMu.Unlock()
	prev := d.snap
	next := &delegationSnapshot{}
	if prev != nil {
		*next = delegationSnapshot{cfg: prev.cfg, templates: prev.templates, cfgPrint: prev.cfgPrint, agentPrint: prev.agentPrint, states: prev.states}
	}
	changed := false
	if prev == nil || !slices.Equal(prev.cfgPrint, stampsOf(d.configFiles(prev.cfg))) {
		d.reloadConfig(next)
		changed = true
	}
	if next.cfg != nil && (prev == nil || changed || next.agentPrint != stampOf(next.agentPrint.path)) {
		d.reloadAgents(next)
		changed = true
	}
	if !changed {
		return prev
	}
	d.snap = next
	return next
}

// configFiles are the files the config is built from: leo.yaml plus the shared
// templates file and follow-lead cache it merges, which can set a template's
// delegation profile without leo.yaml changing.
func (d *delegationSource) configFiles(cfg *config.Config) []string {
	files := []string{d.path}
	if cfg != nil {
		files = append(files, cfg.SourceFiles()...)
	}
	return files
}

// reloadConfig loads the config into next. A failed load keeps the previous
// one, and its files are stamped anyway so a broken file is not retried (or
// logged) until it changes again.
func (d *delegationSource) reloadConfig(next *delegationSnapshot) {
	before := stampsOf(d.configFiles(next.cfg))
	cfg, err := d.load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "bridge: reading delegation config: %v\n", err)
	} else {
		next.cfg, next.states = cfg, newStateMemo()
	}
	if len(before) != len(d.configFiles(next.cfg)) {
		before = stampsOf(d.configFiles(next.cfg))
	}
	next.cfgPrint = before
	if next.states == nil {
		next.states = newStateMemo()
	}
}

// reloadAgents reads the agent -> template map into next.
func (d *delegationSource) reloadAgents(next *delegationSnapshot) {
	next.agentPrint = stampOf(agentstore.FilePath(next.cfg.HomePath))
	next.templates = nil
	if d.loadAgents != nil {
		next.templates = d.loadAgents(next.cfg)
	}
}
