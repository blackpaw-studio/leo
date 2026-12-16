package web

import (
	"fmt"
	"os"
	"sync"
	"time"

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

// delegationSource serves each agent's delegation policy from the config file,
// rereading it only when the file changed: the state pusher asks every
// second per connected agent. A reload that fails keeps the last policy.
// States are built once per delegation profile, not once per agent.
type delegationSource struct {
	path string
	load func() (*config.Config, error)
	// templateOf is the template of the named agent, "" when unknown.
	templateOf func(agent string) string

	mu      sync.Mutex
	modTime time.Time
	size    int64
	loaded  bool
	cfg     *config.Config
	states  map[string]bridge.DelegationState // by delegation profile
}

// ForAgent returns the delegation policy for the named agent: the one for its
// template's delegation profile, or the default profile for an unknown agent.
func (d *delegationSource) ForAgent(agent string) bridge.DelegationState {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.refreshLocked()
	if d.cfg == nil {
		return bridge.DelegationState{}
	}
	profile := ""
	if d.templateOf != nil && agent != "" {
		profile = d.cfg.TemplateDelegationProfile(d.templateOf(agent))
	}
	if state, ok := d.states[profile]; ok {
		return state
	}
	state := delegationStateFromConfig(d.cfg, profile)
	d.states[profile] = state
	return state
}

// refreshLocked reloads the config when the file changed since the last read.
func (d *delegationSource) refreshLocked() {
	info, err := os.Stat(d.path)
	if err == nil && d.loaded && info.ModTime().Equal(d.modTime) && info.Size() == d.size {
		return
	}
	cfg, loadErr := d.load()
	if loadErr != nil {
		fmt.Fprintf(os.Stderr, "bridge: reading delegation config: %v\n", loadErr)
	} else {
		d.cfg, d.states = cfg, map[string]bridge.DelegationState{}
	}
	if err == nil {
		d.modTime, d.size, d.loaded = info.ModTime(), info.Size(), true
	}
}
