package agent

import (
	"errors"
	"fmt"
	"log"
	"maps"
	"sort"
	"time"

	"github.com/blackpaw-studio/leo/internal/agentstore"
	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/session"
)

// SwitchResult describes what a template switch did, so callers can report the
// two things a user cares about: which blueprint the agent now runs, and what
// happened to the conversation.
type SwitchResult struct {
	Name         string `json:"name"`
	FromTemplate string `json:"from_template"`
	ToTemplate   string `json:"to_template"`
	FromHarness  string `json:"from_harness"`
	ToHarness    string `json:"to_harness"`
	// Resumed is true when the target template had an archived session that
	// was handed back, false when it starts a fresh conversation.
	Resumed bool `json:"resumed"`
	// Status is the agent's state after the switch: "running" for a live
	// agent that was stopped and respawned on the new template, "stopped"
	// for a dormant agent whose record was rewritten in place with no
	// respawn.
	Status string `json:"status"`
	// Unchanged marks a no-op: the agent was already on the target template,
	// so nothing was stopped, respawned, or archived.
	Unchanged bool `json:"unchanged,omitempty"`
}

// normalizeHarness maps the empty harness to "claude". Records and templates
// written before the harness field existed leave it unset, and every read site
// has to treat that as claude.
func normalizeHarness(h string) string {
	if h == "" {
		return "claude"
	}
	return h
}

// SwitchTemplate re-points an existing agent at a different template, keeping
// its name, workspace, and worktree, and swapping which conversation is live.
//
// Sessions are per-template. Switching A→B archives A's session id under A in
// the record (SessionsByTemplate) and pops B's back out, so returning to a
// template resumes the conversation it left behind; a template being visited
// for the first time starts fresh. Because the archive is keyed by template
// rather than harness, two templates on the same harness keep separate
// conversations.
//
// A running agent is stopped and respawned on the new template's wiring. A
// dormant (stopped) agent is rewritten in place — there is no process to
// bounce, and it comes up on the new template the next time it is started.
// Every dormant record is fully intact (Stop always keeps the record and its
// SessionID now, whatever the workspace type), so there is nothing left that
// makes rewriting one unsafe. Agents with no record, undefined templates, and
// agents backing a `runtime: persistent` task are all refused too (see the
// guards below).
//
// The record is saved before the respawn so a daemon restart racing this call
// sees the new template rather than the old one, which does mean a failed
// respawn leaves the agent down on the new template; re-running the switch (or
// `leo agent restart`) recovers, exactly as it does for Reset.
func (m *Manager) SwitchTemplate(name, template string) (SwitchResult, error) {
	cfg, err := m.cfgLoader()
	if err != nil {
		return SwitchResult{}, fmt.Errorf("loading config: %w", err)
	}
	tmpl, ok := cfg.Templates[template]
	if !ok {
		return SwitchResult{}, fmt.Errorf("no template %q in config", template)
	}
	stored, err := agentstore.Load(agentstore.FilePath(cfg.HomePath))
	if err != nil {
		return SwitchResult{}, fmt.Errorf("loading agentstore: %w", err)
	}
	rec, ok := stored[name]
	if !ok {
		return SwitchResult{}, fmt.Errorf("no agentstore record for %q (cannot switch the template of an unpersisted agent)", name)
	}
	if err := m.checkMovable(rec); err != nil {
		return SwitchResult{}, err
	}

	_, live := m.sup.EphemeralAgents()[name]
	status := "running"
	if !live {
		// Not live and not dormant either: a crashed-without-cleanup record
		// this manager has no lifecycle verb for yet. Refuse rather than
		// silently rewriting a record no supervisor is tracking.
		if !rec.Stopped {
			return SwitchResult{}, fmt.Errorf("agent %q is neither running nor stopped (its record may be stale)", name)
		}
		status = "stopped"
	}

	if rec.Template == template {
		return SwitchResult{
			Name: name, FromTemplate: rec.Template, ToTemplate: template,
			FromHarness: normalizeHarness(rec.Harness), ToHarness: normalizeHarness(rec.Harness),
			Status: status, Unchanged: true,
		}, nil
	}
	if task, kind, bound := persistentBindingFor(cfg, name); bound {
		if kind == config.TargetOwner {
			return SwitchResult{}, fmt.Errorf(
				"agent %q is the owner target of persistent task %q, which binds to it by name — change tasks.%s.owner in config instead of switching the agent",
				name, task, task)
		}
		return SwitchResult{}, fmt.Errorf(
			"agent %q backs persistent task %q, which binds to it by name — change tasks.%s.template in config instead of switching the agent",
			name, task, task)
	}

	// resumeIDFor, not rec.SessionID: a /clear starts a session the store never
	// saw, and the archive has to file away the conversation the agent is
	// actually in or switching back resurrects a dead thread.
	// resumeIDFor, not rec.SessionID: a /clear starts a session the store never
	// saw, and the archive has to file away the conversation the agent is
	// actually in or switching back resurrects a dead thread.
	next := withTemplate(rec, template, normalizeHarness(cfg.TemplateHarness(tmpl)), ResumeIDFor(rec))
	// archived is what the arriving template left behind — the difference
	// between "rejoin that conversation" and "there isn't one yet".
	archived := next.SessionID
	resumeID := archived
	isClaude := next.Harness == "claude"

	// Idle-suspend cascades from the arriving template like the rest of the
	// wiring; the stored interval describes the one being left. A per-spawn
	// --idle-suspend override cannot be told apart from a resolved value on
	// the record, so it does not survive a switch — the same trade the env
	// rebuild makes.
	next.IdleSuspendAfter = ""
	if d := cfg.ResolveIdleSuspend(tmpl, ""); d > 0 {
		next.IdleSuspendAfter = d.String()
	}

	// Resolve the new wiring BEFORE stopping anything: a template that cannot
	// produce launch args must fail the switch with the agent still running,
	// not leave it dead on a template it never reached.
	args, env, secrets, err := resolveTemplateWiring(cfg, next, tmpl, m.webToken, m.leoMCP, rebuildEnvFromTemplate, m.env)
	if errors.Is(err, errWiringNotBuilt) {
		return SwitchResult{}, fmt.Errorf("building %s wiring for template %q failed (agent left on %q; see the daemon log)", next.Harness, template, rec.Template)
	}
	if err != nil {
		return SwitchResult{}, fmt.Errorf("switching to template %q: %w (agent left on %q)", template, err, rec.Template)
	}
	if isClaude {
		if resumeID != "" {
			args = ResumeArgs(args, resumeID)
		} else {
			// First visit to this claude template: mint a session id the same
			// way a fresh spawn does, so leo knows the conversation it just
			// started instead of having to rediscover it from disk.
			resumeID = session.NewID()
			args = append(args, "--session-id", resumeID)
		}
	}
	// Non-claude harnesses take no session flag here: their driver's
	// SessionArgsRefresher reads the id off the RECORD at launch, and an empty
	// id re-arms post-hoc discovery for a fresh conversation.
	next.ClaudeArgs = args
	next.Env, next.EnvSecrets = env, secrets
	next.EnvLayered = true // the env was just rebuilt layer by layer
	// next started as a copy of rec (see withTemplate), so it still carries
	// the DEPARTING template's OpeningBriefID — a claude-only field that has
	// no meaning for the arriving template (which may not even be claude) and
	// whose brief file a later RestoreAgents/Reset must never replay into the
	// wrong conversation. Same fix as Start/Restart: clear it here, alongside
	// the fresh promptless ClaudeArgs rebuild above; SweepOpeningPromptBriefs
	// cleans up the now-orphaned file.
	next.OpeningBriefID = ""

	if status == "stopped" {
		// Nothing to bounce, and no minted session id to keep: the agent will
		// not launch until Start runs, and Start rebuilds its args from the
		// record, so storing an id for a session nothing has created yet would
		// hand it a --resume for a conversation that does not exist. Fall back
		// to exactly what the arriving template had archived — which may be a
		// real session to rejoin, or nothing at all. Stopped and WakeOnMessage
		// carry over unchanged: the switch is a pure rewrite, not a dormancy
		// transition.
		next.SessionID = archived
		if isClaude {
			next.ClaudeArgs = ResumeArgs(args, archived)
		}
		next.SessionPinnedAt = pin(time.Now())
		next.Stopped = rec.Stopped
		next.WakeOnMessage = rec.WakeOnMessage
		if err := agentstore.Save(cfg.HomePath, next); err != nil {
			return SwitchResult{}, fmt.Errorf("saving switched agent record: %w", err)
		}
		m.publishRecordAppearance(cfg, next)
		return switchResult(rec, next, status), nil
	}

	// Not a dormancy transition — the switch immediately spawns the arriving
	// template below (or marks the record dormant itself on a failed
	// respawn, further down), so this kill never carries WakeOnMessage.
	if err := m.checkLaunchable(next.Harness); err != nil {
		return SwitchResult{}, fmt.Errorf("switching %q to template %q: %w", name, template, err)
	}
	if err := m.sup.StopAgent(name, false); err != nil {
		return SwitchResult{}, fmt.Errorf("stopping agent for template switch: %w", err)
	}
	// Stamped after the stop, not before: the departing process can still be
	// flushing its transcript on the way down, and a pin predating that write
	// would let ResumeIDFor prefer the conversation just switched away from.
	next.SessionPinnedAt = pin(time.Now())

	// Persist before the respawn so a racing RestoreAgents brings the agent up
	// on the new template, not the departing one — and with the ARCHIVED id,
	// because a non-claude harness's driver reads the session to resume off
	// this record at launch. A minted claude id is held back until the spawn
	// succeeds: it names a session that does not exist yet, and a restore that
	// tried to --resume it would crash-loop.
	pending := next
	pending.SessionID = archived
	if err := agentstore.Save(cfg.HomePath, pending); err != nil {
		return SwitchResult{}, fmt.Errorf("saving switched agent record: %w", err)
	}

	if err := m.sup.SpawnAgent(SpawnRequest{
		Name:       next.Name,
		ClaudeArgs: next.ClaudeArgs,
		WorkDir:    next.Workspace,
		Env:        next.Env,
		EnvSecrets: next.EnvSecrets,
		WebPort:    next.WebPort,
		WebToken:   m.webToken,
		Harness:    next.Harness,
	}); err != nil {
		// The agent is stopped and the arriving template's session has already
		// been popped out of the archive, so it survives only on the record.
		// Mark it dormant (not wakeable): that is the one state a down agent
		// can come back from with its conversation (Start), and re-running
		// the switch could not, since it refuses an agent that is neither
		// running nor stopped.
		down := next
		down.SessionID = archived
		down.Stopped = true
		down.WakeOnMessage = false
		if saveErr := agentstore.Save(cfg.HomePath, down); saveErr != nil {
			log.Printf("agent %q: could not mark stopped after a failed switch: %v", name, saveErr)
		}
		return SwitchResult{}, fmt.Errorf("respawning %q on template %q: %w (the agent is stopped on %s — 'leo agent start %s' brings it back)", name, template, err, template, name)
	}

	next.SessionID = resumeID
	if err := agentstore.Save(cfg.HomePath, next); err != nil {
		log.Printf("agent %q switched to template %q but agentstore.Save failed: %v — session id may lag until next save", name, template, err)
	}
	m.publishRecordAppearance(cfg, next)
	return switchResult(rec, next, status), nil
}

// pin returns a pointer to t for agentstore.Record.SessionPinnedAt, whose nil
// means "never switched".
func pin(t time.Time) *time.Time { return &t }

// withTemplate returns a copy of rec re-pointed at template/harness, with the
// session archive rotated: departingSession is filed under the template being
// left and the arriving template's id is popped back out. rec is never mutated.
//
// The caller stamps SessionPinnedAt afterwards — after stopping a running
// agent, so the pin postdates any transcript the departing process flushes on
// its way down. NoResume is cleared because it describes a quick-exit on the
// template being left behind.
func withTemplate(rec agentstore.Record, template, harness, departingSession string) agentstore.Record {
	archive := maps.Clone(rec.SessionsByTemplate)
	if archive == nil {
		archive = map[string]string{}
	}
	// An agent with no template (a from-agent spawn that inherited none) has
	// no key to file its session under; it is dropped rather than misfiled.
	if rec.Template != "" && departingSession != "" {
		archive[rec.Template] = departingSession
	}
	restored := archive[template]
	delete(archive, template)

	next := rec
	next.Template = template
	next.Harness = harness
	next.SessionID = restored
	next.NoResume = false
	next.SessionsByTemplate = archive
	if len(archive) == 0 {
		next.SessionsByTemplate = nil
	}
	return next
}

func switchResult(from, to agentstore.Record, status string) SwitchResult {
	return SwitchResult{
		Name:         to.Name,
		FromTemplate: from.Template,
		ToTemplate:   to.Template,
		FromHarness:  normalizeHarness(from.Harness),
		ToHarness:    normalizeHarness(to.Harness),
		Resumed:      to.SessionID != "" && to.SessionID == from.SessionsByTemplate[to.Template],
		Status:       status,
	}
}

// PersistentTaskFor reports the first `runtime: persistent` task whose
// target agent is name.
func PersistentTaskFor(cfg *config.Config, name string) (string, bool) {
	return persistentTaskFor(cfg, name)
}

// PersistentTaskBinding is PersistentTaskFor plus how the task targets name
// (template, implicit, or owner).
func PersistentTaskBinding(cfg *config.Config, name string) (string, config.TargetKind, bool) {
	return persistentBindingFor(cfg, name)
}

// persistentTaskFor reports the first `runtime: persistent` task whose target
// agent is name. Those tasks bind to their agent by name (config.ResolveTaskTarget),
// so switching that agent's template would silently redirect a scheduled task's
// prompts into a template it was never configured for — including, when the
// harness changes, one that cannot deliver its channels at all.
func persistentTaskFor(cfg *config.Config, name string) (string, bool) {
	task, _, ok := persistentBindingFor(cfg, name)
	return task, ok
}

// persistentBindingFor finds the persistent task targeting name and how. A
// template or implicit binding outranks an owner binding (it also owns the
// agent's wiring), and ties break by task name, so the answer does not depend
// on map order.
func persistentBindingFor(cfg *config.Config, name string) (string, config.TargetKind, bool) {
	taskNames := make([]string, 0, len(cfg.Tasks))
	for taskName, task := range cfg.Tasks {
		if task.Runtime == "persistent" {
			taskNames = append(taskNames, taskName)
		}
	}
	sort.Strings(taskNames)

	owned := ""
	for _, taskName := range taskNames {
		target, err := cfg.ResolveTaskTarget(taskName)
		if err != nil || target.Agent != name {
			continue
		}
		if target.Kind != config.TargetOwner {
			return taskName, target.Kind, true
		}
		if owned == "" {
			owned = taskName
		}
	}
	if owned != "" {
		return owned, config.TargetOwner, true
	}
	return "", config.TargetTemplate, false
}

// templateOf returns the template an existing agent's wiring is rebuilt from.
// An implicit persistent-task agent has no entry in cfg.Templates — its
// template is synthesized from the task's own fields — so it is reconstructed
// via ResolveTaskTarget; every other agent is looked up by its record's name.
func templateOf(cfg *config.Config, rec agentstore.Record) (config.TemplateConfig, bool) {
	if task, bound := persistentTaskFor(cfg, rec.Name); bound {
		if target, err := cfg.ResolveTaskTarget(task); err == nil && target.Kind == config.TargetImplicit {
			return target.Template, true
		}
	}
	tmpl, ok := cfg.Templates[rec.Template]
	return tmpl, ok
}

// Sources of an agent's effective environments.
const (
	EnvironmentsOverride = "override"
	EnvironmentsDefault  = "default"
)

// ResolveAgentEnvironments returns the effective ordered environment names for
// an agent (its own override, else its template's or task's list, else the
// defaults), whether they are the agent's "override" or the "default", and an
// error — a *config.UnknownEnvironmentError — when a name is no longer defined.
// The names are reported even alongside the error.
func ResolveAgentEnvironments(cfg *config.Config, name, template string, override []string) ([]string, string, error) {
	var templateNames []string
	if tmpl, ok := templateOf(cfg, agentstore.Record{Name: name, Template: template}); ok {
		templateNames = tmpl.Environments
	}
	names := cfg.EnvironmentNames(override, templateNames)
	source := EnvironmentsDefault
	if len(override) > 0 {
		source = EnvironmentsOverride
	}
	_, err := cfg.MergeEnvironments(names)
	return names, source, err
}

// EnvironmentsView is ResolveAgentEnvironments shaped for the observability
// wire: names is never nil, and a resolution failure becomes the message string
// (nil when healthy). A nil cfg reports the agent's override, if any, unchecked.
func EnvironmentsView(cfg *config.Config, name, template string, override []string) (names []string, source string, errMsg *string) {
	if cfg == nil {
		source = EnvironmentsDefault
		if len(override) > 0 {
			source = EnvironmentsOverride
		}
		return append([]string{}, override...), source, nil
	}
	names, source, err := ResolveAgentEnvironments(cfg, name, template, override)
	if names == nil {
		names = []string{}
	}
	if err != nil {
		msg := err.Error()
		errMsg = &msg
	}
	return names, source, errMsg
}

// CheckEnvironments reports whether every named environment rec's launch is
// built from (its own override, else its template's list) still exists in cfg.
// The error is a *config.UnknownEnvironmentError. Boot-time restoration uses
// it to refuse a fresh launch from an env snapshot whose environment was
// deleted, without re-resolving the snapshot itself.
func CheckEnvironments(cfg *config.Config, rec agentstore.Record) error {
	_, _, err := ResolveAgentEnvironments(cfg, rec.Name, rec.Template, rec.Environments)
	return err
}
