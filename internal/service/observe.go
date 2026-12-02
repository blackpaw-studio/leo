package service

import (
	"fmt"
	"os"
	"time"

	"github.com/blackpaw-studio/leo/internal/agent"
	"github.com/blackpaw-studio/leo/internal/agentstore"
	"github.com/blackpaw-studio/leo/internal/bridge"
	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/daemon"
	"github.com/blackpaw-studio/leo/internal/observe"
)

// SetPublisher wires an observe.Publisher into the supervisor so agent
// lifecycle transitions are announced on the event bus. Optional: an unset
// (nil) publisher makes every publish call a safe no-op, so existing
// NewSupervisor callers are unaffected.
func (s *Supervisor) SetPublisher(p observe.Publisher) {
	s.mu.Lock()
	s.publisher = p
	s.mu.Unlock()
}

// SetAttention wires the per-agent attention store the supervisor drives on
// launch, unexpected exit, and stop. Optional: nil disables attention.
func (s *Supervisor) SetAttention(a *observe.AttentionStore) {
	s.mu.Lock()
	s.attention = a
	s.mu.Unlock()
}

// attentionStore returns the wired store (possibly nil; its methods are
// nil-safe).
func (s *Supervisor) attentionStore() *observe.AttentionStore {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.attention
}

// SetProgress wires the agent task progress store the supervisor clears when
// an agent stops. Optional: nil disables the clearing.
func (s *Supervisor) SetProgress(p *observe.ProgressStore) {
	s.mu.Lock()
	s.progress = p
	s.mu.Unlock()
}

// progressStore returns the wired store (possibly nil; its methods are
// nil-safe).
func (s *Supervisor) progressStore() *observe.ProgressStore {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.progress
}

// SetAutoCommands wires the automatic-command tracker the supervisor drops an
// agent's launch from when it stops. Optional: nil disables the dropping.
func (s *Supervisor) SetAutoCommands(a *observe.AutoCommands) {
	s.mu.Lock()
	s.autoCmds = a
	s.mu.Unlock()
}

// autoCommands returns the wired tracker (possibly nil; its methods are
// nil-safe).
func (s *Supervisor) autoCommands() *observe.AutoCommands {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.autoCmds
}

// markAttention transitions an already-tracked agent's attention, but only
// while id is still that name's registered live generation. Unlike
// isStaleLocked, a missing identity counts as stale here: StopAgent removes
// it before recording its own transition, and a dying goroutine must not
// overwrite that.
func (s *Supervisor) markAttention(name string, id *procIdentity, state observe.AttentionState) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if cur, ok := s.identities[name]; !ok || cur != id {
		return
	}
	s.attention.SetIfTracked(name, state)
}

// clearProgress removes name's advertised tasks when its launch ends
// unexpectedly (the token they were reported under is revoked), but only
// while id is still that name's registered live generation: a dying
// goroutine must not wipe the tasks of the agent that replaced it.
func (s *Supervisor) clearProgress(name string, id *procIdentity) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if cur, ok := s.identities[name]; !ok || cur != id {
		return
	}
	s.progress.RemoveNonFailed(name)
}

// launchAttention sets name's initial attention on launch/adopt, for the
// live generation only, and only while name has none: SpawnAgent's preset,
// a hook that landed once the token was registered, or a restart's errored
// all win over it.
func (s *Supervisor) launchAttention(name string, id *procIdentity, state observe.AttentionState) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if cur, ok := s.identities[name]; !ok || cur != id {
		return
	}
	s.attention.SetIfUntracked(name, state)
}

// restoreAttention re-establishes name's at-rest attention from before a
// daemon restart for the adopted launch carrying token, for the live
// generation only. It is a no-op when SpawnAgent already restored it.
func (s *Supervisor) restoreAttention(name string, id *procIdentity, token string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if cur, ok := s.identities[name]; !ok || cur != id {
		return
	}
	s.attention.Restore(name, token)
}

// dropAttention removes name's attention when its live generation launched
// without hooks, so the field reads absent rather than stale.
func (s *Supervisor) dropAttention(name string, id *procIdentity) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if cur, ok := s.identities[name]; !ok || cur != id {
		return
	}
	s.attention.Remove(name)
}

// registerAttentionToken routes token's hooks to name, for the live
// generation only: once StopAgent has dropped the identity, a racing launch
// can no longer register behind StopAgent's unregister.
func (s *Supervisor) registerAttentionToken(name string, id *procIdentity, token string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if cur, ok := s.identities[name]; !ok || cur != id {
		return
	}
	s.attention.RegisterToken(token, name)
}

// bindAttentionLaunch files the attention of id's agent under the bridged
// launch that will connect under key with token launch, for the live
// generation only. It runs before the key is opened, so nothing the mod
// reports under it (an adopted session's mod reconnects at once) can
// precede the binding: what the bridge counts by key holds that agent's
// turn (B-051) under whatever name it has. It binds the identity's current
// name: a rename since the launch began is the attention store's to carry
// (Move), and a binding made after it wins over the moved one.
func (s *Supervisor) bindAttentionLaunch(id *procIdentity, key, launch string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	name := id.Name()
	if cur, ok := s.identities[name]; !ok || cur != id {
		return
	}
	s.attention.BindBridgeKey(key, bridge.LaunchID(key, launch), name)
}

// unbindAttentionLaunch retires a bridged launch's binding (see
// bindAttentionLaunch) once it ends or never opened, unless a later launch
// has taken the key since.
func (s *Supervisor) unbindAttentionLaunch(key, launch string) {
	s.attentionStore().UnbindBridgeLaunch(key, bridge.LaunchID(key, launch))
}

// endLaunchToken retires a launch's token that will never run again: it
// stops routing and is cleared from the store unless a newer launch has
// already replaced it.
func (s *Supervisor) endLaunchToken(homePath, name, token string) {
	if token == "" {
		return
	}
	s.autoCommands().Drop(token)
	s.attentionStore().UnregisterToken(token)
	if err := agentstore.ClearAttentionToken(homePath, name, token); err != nil {
		fmt.Fprintf(os.Stderr, "[%s] clearing attention token: %v\n", name, err)
	}
}

// publish is a nil-safe no-op when no publisher has been configured.
func (s *Supervisor) publish(ev observe.Event) {
	s.mu.RLock()
	p := s.publisher
	s.mu.RUnlock()
	if p == nil {
		return
	}
	p.Publish(ev)
}

// SessionNames returns the current agent-name -> tmux-session-name mapping
// for every live ephemeral agent, satisfying the accessor observe.NewTracker
// needs to sweep tmux activity. Reads through the live procIdentity handles
// (the same source RenameAgent keeps in sync) rather than deriving the
// session name a second time, so the "leo-<name>" convention stays defined in
// exactly one place (agent.SessionName, via procIdentity.SessionName).
func (s *Supervisor) SessionNames() map[string]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make(map[string]string, len(s.identities))
	for name, id := range s.identities {
		result[name] = id.SessionName()
	}
	return result
}

// spawnedAgentView builds the observe.Agent carried on an agent_spawned
// event. Template/Repo/Branch come from the agentstore record for spec.Name
// — agent.Manager persists that record BEFORE calling SpawnAgent (see its
// doc comment), so it is reliably present by the time we publish here — and
// Model comes from the defaults->template->agent cascade via s.configPath.
// Both lookups degrade to zero-valued fields (never guessed) if the record
// or config isn't available, e.g. in tests that construct a bare Supervisor.
func (s *Supervisor) spawnedAgentView(spec daemon.AgentSpawnSpec, spawnedAt time.Time) observe.Agent {
	a := observe.Agent{
		Name:      spec.Name,
		Workspace: spec.WorkDir,
		Harness:   spec.Harness,
		Status:    observe.StatusStarting,
		StartedAt: spawnedAt,
	}
	if att, ok := s.attentionStore().Get(spec.Name); ok {
		a.Attention = &att
	}

	var override []string
	var manual *agentstore.Appearance
	if records, err := agentstore.Load(agentstore.FilePath(s.homePath)); err == nil {
		if rec, ok := records[spec.Name]; ok {
			a.Template = rec.Template
			a.Repo = rec.Repo
			a.Branch = rec.Branch
			if !rec.SpawnedAt.IsZero() {
				at := rec.SpawnedAt
				a.SpawnedAt = &at
			}
			override = rec.Environments
			manual = rec.Appearance
		}
	}

	var cfg *config.Config
	if s.configPath != "" {
		if loaded, err := config.Load(s.configPath); err == nil {
			cfg = loaded
		}
	}
	if cfg != nil && a.Template != "" {
		if tmpl, ok := cfg.Templates[a.Template]; ok {
			a.Model = cfg.TemplateModel(tmpl)
		}
	}
	a.Brief = s.storedBrief(spec.Name)
	a.Environments, a.EnvironmentsSource, a.EnvironmentError = agent.EnvironmentsView(cfg, spec.Name, a.Template, override)
	a.Appearance = agent.AgentAppearance(cfg, spec.Name, a.Template, override, manual)

	return a
}

// environmentsViewOf is the environments view of the agent filed under name in
// the agentstore, against current config. A missing record or config degrades
// to an empty default view rather than a guess.
func (s *Supervisor) environmentsViewOf(name string) ([]string, string, *string) {
	var template string
	var override []string
	if records, err := agentstore.Load(agentstore.FilePath(s.homePath)); err == nil {
		if rec, ok := records[name]; ok {
			template, override = rec.Template, rec.Environments
		}
	}
	var cfg *config.Config
	if s.configPath != "" {
		if loaded, err := config.Load(s.configPath); err == nil {
			cfg = loaded
		}
	}
	return agent.EnvironmentsView(cfg, name, template, override)
}
