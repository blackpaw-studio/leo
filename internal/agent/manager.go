// Package agent owns the lifecycle of ephemeral Leo agents — template resolution,
// workspace setup, claude arg construction, supervisor registration, and persistence.
// It is consumed by the web UI, the daemon socket handlers, and the CLI, so all three
// share a single source of truth.
package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/blackpaw-studio/leo/internal/agentstore"
	"github.com/blackpaw-studio/leo/internal/brief"
	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/git"
	"github.com/blackpaw-studio/leo/internal/harness"
	claudeharness "github.com/blackpaw-studio/leo/internal/harness/claude"
	codexharness "github.com/blackpaw-studio/leo/internal/harness/codex"
	"github.com/blackpaw-studio/leo/internal/leomcp"
	"github.com/blackpaw-studio/leo/internal/observe"
	"github.com/blackpaw-studio/leo/internal/secretenv"
	"github.com/blackpaw-studio/leo/internal/session"
	"github.com/blackpaw-studio/leo/internal/tmux"
)

// gitFetchTimeout bounds the single `git fetch` issued at the start of a
// worktree spawn so a flaky network can't stall the daemon indefinitely.
const gitFetchTimeout = 60 * time.Second

// maxNameReservationAttempts bounds the suffix-retry loop when a desired
// agent name is already claimed. A high cap protects against runaway loops
// without hurting the common case (one or two concurrent spawns).
const maxNameReservationAttempts = 1000

// Supervisor is the subset of service.Supervisor that the Manager needs.
// Defined here so callers inject an implementation.
//
// ReserveAgent/ReleaseAgent let the Manager atomically claim a name before
// doing slow pre-spawn work (fetch, worktree add) so concurrent spawns fail
// fast instead of racing to completion.
type Supervisor interface {
	ReserveAgent(name string) error
	ReleaseAgent(name string)
	SpawnAgent(spec SpawnRequest) error
	// StopAgent stops name's live process. wakeOnMessage is forwarded onto
	// the published observe.AgentStoppedPayload verbatim — true only when
	// this stop is a dormancy transition an inbound message may reverse
	// (Manager.Stop's live path); every transient kill ahead of a
	// respawn (Reset, Restart, template switch) passes false.
	StopAgent(name string, wakeOnMessage bool) error
	RenameAgent(old, new string) error
	EphemeralAgents() map[string]ProcessState
}

// mailKeeper is the part of a Supervisor (service.Supervisor) that keeps
// agents' undelivered messages: what a stopped agent's rename moves and a
// deletion drops. A live agent's messages move with RenameAgent.
type mailKeeper interface {
	RenameAgentMail(oldName, newName string) error
	DropAgentMail(name string)
}

// claudeGuard is the part of a Supervisor that says whether a launch on a
// harness could start: for claude, whether the CLI resolves right now (see
// service.Supervisor.ClaudeAvailable).
type claudeGuard interface {
	ClaudeAvailable(harnessName string) error
}

// checkLaunchable fails with ErrClaudeNotFound when a launch on harnessName
// could not start. Run BEFORE stopping a live agent that is about to be
// relaunched, so a missing claude never costs the running session.
func (m *Manager) checkLaunchable(harnessName string) error {
	guard, ok := m.sup.(claudeGuard)
	if !ok {
		return nil
	}
	return guard.ClaudeAvailable(harnessName)
}

// staleMailGuard is the part of a Supervisor that says whether a name's
// outbox still holds messages (see service.Supervisor.CheckNoAgentMail).
type staleMailGuard interface {
	CheckNoAgentMail(name string) error
}

// checkNoStaleMail refuses a brand-new agent the name agentName while its
// outbox holds a former holder's messages: its first launch would carry
// them. As for a rename onto such a name, they stay for a person to deal
// with (outbox.ErrNameHasMessages names their file).
func (m *Manager) checkNoStaleMail(agentName string) error {
	guard, ok := m.sup.(staleMailGuard)
	if !ok {
		return nil
	}
	return guard.CheckNoAgentMail(agentName)
}

// ConfigLoader returns the current config. It is invoked on every Manager call so
// the Manager picks up config edits without a restart.
type ConfigLoader func() (*config.Config, error)

// Manager is the central agent-lifecycle component.
type Manager struct {
	cfgLoader ConfigLoader
	sup       Supervisor
	tmuxPath  string
	// webToken is the daemon's API bearer token, propagated into every
	// SpawnRequest so the supervisor can export LEO_API_TOKEN for the
	// agent's MCP server.
	webToken string
	// env expands variables in environment values (see config.Expander); the
	// zero value reads the daemon's own process environment.
	env config.Expander
	// leoMCP is the leo binary agents launch as their leo MCP server. The
	// zero value runs the bare "leo" from the agent's PATH.
	leoMCP leomcp.Server
	// publisher announces the lifecycle transitions Manager itself decides
	// never to forward to sup (a stopped/suspended agent has no live process
	// for sup.StopAgent/RenameAgent to act on, so those calls — and their
	// publishes — are skipped entirely on that path; see Stop and Rename).
	// Optional: nil (the default) makes publish a safe no-op, matching
	// service.Supervisor's own publisher seam.
	publisher observe.Publisher
	// attention is the per-agent attention store. Delete drops an agent's
	// entry and Rename carries it to the new name. nil-safe.
	attention *observe.AttentionStore
	// progress holds advertised tasks; a live rename re-keys them.
	progress *observe.ProgressStore
	// bridgeCapable reports whether a claude agent launched now would load
	// the leo bridge, which delivers the opening prompt instead of argv.
	// nil means never. See SetBridgeCapable.
	bridgeCapable func() bool
	// bridgeStatus reads a live agent's Record.Bridge and BridgePending;
	// nil leaves them empty.
	bridgeStatus func(name string) BridgeStatus
	// isReady reports whether the daemon has finished restoring agents; nil
	// means ready. See SetReadiness.
	isReady func() bool
	// goneMu guards gone: it is set after the daemon is already serving.
	goneMu sync.Mutex
	// gone is told when an agent is stopped by an operator or deleted, so
	// whatever was waiting on it can close. See SetGoneHook.
	gone func(name string)
	// moveMu guards moves, the in-flight move/copy locks by agent name (see
	// BeginMove).
	moveMu sync.Mutex
	moves  map[string]MoveMode
	// nameObserver is told when an agent is deleted or renamed, so state kept
	// by agent name elsewhere (the sidebar layout) follows. nil-safe. See
	// SetNameObserver.
	nameObserver NameObserver
	// createObserver is told when an agent is newly created by a spawn (never
	// by a restore, rename, move or start). nil-safe. See SetCreateObserver.
	createObserver CreateObserver
}

// NameObserver is told about agents leaving or changing name, for state keyed
// by agent name that lives outside the agentstore. Calls come after the
// change is persisted.
type NameObserver interface {
	AgentRemoved(name string)
	AgentRenamed(oldName, newName string)
}

// SetNameObserver wires the observer told of deleted and renamed agents.
// Optional; daemon boot is the only production caller, before the Manager
// serves anything.
func (m *Manager) SetNameObserver(o NameObserver) {
	m.nameObserver = o
}

// CreateObserver is told when an agent has just been created: a spawn
// (including a task's ensure-exists spawn and a from-agent copy) that
// succeeded and persisted its record. It is not told of boot restores,
// renames, moves (Receive) or Start, so it can act once per agent lifetime.
// The Record is a copy, with Environments set to the spawn's override.
type CreateObserver interface {
	AgentCreated(rec Record)
}

// SetCreateObserver wires the observer told of newly created agents.
// Optional; daemon boot is the only production caller, before the Manager
// serves anything.
func (m *Manager) SetCreateObserver(o CreateObserver) {
	m.createObserver = o
}

// notifyCreated tells the create observer about a successful spawn. It hands
// over a copy carrying the spawn's environment override, which the returned
// Record does not.
func (m *Manager) notifyCreated(rec Record, spec SpawnSpec) {
	if m.createObserver == nil {
		return
	}
	rec.Environments = slices.Clone(spec.Environments)
	m.createObserver.AgentCreated(rec)
}

// SetGoneHook sets a callback told the name of an agent that is gone: stopped
// by an operator (not suspended for idleness, which a message undoes) or
// deleted. Optional; daemon boot is the only production caller.
func (m *Manager) SetGoneHook(fn func(name string)) {
	m.goneMu.Lock()
	defer m.goneMu.Unlock()
	m.gone = fn
}

// notifyGone calls the gone hook, outside its lock.
func (m *Manager) notifyGone(name string) {
	m.goneMu.Lock()
	fn := m.gone
	m.goneMu.Unlock()
	if fn != nil {
		fn(name)
	}
}

// SetBridgeCapable tells the Manager how to learn whether claude launches
// load the leo bridge; when they do, a claude opening prompt is not held to
// the argv limit (see resolveOpeningPrompt).
func (m *Manager) SetBridgeCapable(capable func() bool) {
	m.bridgeCapable = capable
}

// SetReadiness tells the Manager how to learn whether the daemon has finished
// restoring agents. Until it does, a stored record that is neither live nor
// Stopped is awaiting restore (status "restoring"), not stopped. nil means
// always ready — the CLI-local and test default.
func (m *Manager) SetReadiness(isReady func() bool) {
	m.isReady = isReady
}

// restoring reports whether the daemon is still restoring its agents.
func (m *Manager) restoring() bool {
	return m.isReady != nil && !m.isReady()
}

// notLiveStatus is the status of a stored record with no live process:
// "stopped", except that before the daemon is ready a record not marked
// Stopped is simply awaiting restore, so it reports "restoring".
func (m *Manager) notLiveStatus(rec agentstore.Record) string {
	if !rec.Stopped && m.restoring() {
		return "restoring"
	}
	return "stopped"
}

// SetBridgeStatus tells the Manager how to read a live agent's bridge
// status (Record.Bridge and BridgePending) for List.
func (m *Manager) SetBridgeStatus(status func(name string) BridgeStatus) {
	m.bridgeStatus = status
}

// openingPromptLimit is the largest claude opening prompt a spawn accepts
// now: argv's, unless the bridge will deliver it.
func (m *Manager) openingPromptLimit() int {
	if m.bridgeCapable != nil && m.bridgeCapable() {
		return MaxBridgedOpeningBytes
	}
	return claudeharness.ArgvPromptLimit
}

// SetAttention wires the attention store. Optional; daemon boot is the only
// production caller.
func (m *Manager) SetAttention(a *observe.AttentionStore) {
	m.attention = a
}

// SetProgress wires the agent task progress store, so a live rename takes
// the agent's tasks along. Optional; daemon boot is the only production
// caller.
func (m *Manager) SetProgress(p *observe.ProgressStore) {
	m.progress = p
}

// SetPublisher wires an observe.Publisher into the Manager, for lifecycle
// transitions that happen purely against the agentstore (no live sup call).
// Optional; daemon boot is the only production caller.
// SetLeoMCP sets the leo binary agents launch as their leo MCP server —
// the daemon's own executable, so an agent never runs a different leo's
// MCP server than the daemon that spawned it.
func (m *Manager) SetLeoMCP(s leomcp.Server) {
	m.leoMCP = s
}

func (m *Manager) SetPublisher(p observe.Publisher) {
	m.publisher = p
}

// publish is a nil-safe no-op when no publisher has been configured.
func (m *Manager) publish(ev observe.Event) {
	if m.publisher == nil {
		return
	}
	m.publisher.Publish(ev)
}

// New constructs a Manager. tmuxPath is used for Logs (tmux capture-pane); pass the
// empty string to have the Manager look up tmux from $PATH on demand. webToken is
// the daemon's API bearer token; pass the empty string to leave LEO_API_TOKEN unset
// (the MCP server will fail fast, matching the "web auth required" invariant).
func New(cfgLoader ConfigLoader, sup Supervisor, tmuxPath, webToken string) *Manager {
	return &Manager{cfgLoader: sanitizeConfigErrors(cfgLoader), sup: sup, tmuxPath: tmuxPath, webToken: webToken}
}

// SpawnSpec describes a spawn request in terms of high-level intent.
type SpawnSpec struct {
	Template string // required — template name from config.Templates
	// Repo is optional. owner/repo clones into the template workspace; a bare
	// name reuses the template workspace under a per-name subdir; empty runs
	// the template as-is (agent named after the template) in its dedicated
	// workspace, or in <shared agents root>/<agent name> when the template has
	// no dedicated workspace — never in the shared root itself.
	// Branch (worktree mode) requires a non-empty owner/repo.
	Repo string
	// Workspace, when non-empty, is an absolute local directory (git repo or
	// not) the agent runs in instead of any template workspace. It is
	// validated and symlink-resolved by Spawn, persisted on the record, and
	// never created or removed by leo. Incompatible with Repo, Branch and
	// FromAgent.
	Workspace string
	Name      string // optional — overrides the derived agent name
	Branch    string // optional — when non-empty, spawn in a dedicated worktree on this branch
	Base      string // optional — base ref for new branches (defaults to origin HEAD)
	// FromAgent, when non-empty, derives the spawn from an existing agent's
	// record: template and env are inherited, and the source workspace (or
	// canonical, for worktree sources) becomes the git canonical. Requires
	// Branch; Template and Repo must be empty. Works for any agent whose
	// workspace is a git repository — no owner/repo needed.
	FromAgent string
	// Prompt, when non-empty, is delivered to the agent as the opening turn of
	// its interactive session (appended as the trailing positional claude arg).
	Prompt string
	// Env is merged over the template's env for this spawn only. Per-spawn keys
	// win on collision. Lets a caller hand the agent context like SLACK_THREAD_TS.
	Env map[string]string
	// Environments, when non-empty, replaces the template's (or defaults')
	// ordered list of named environments for this agent. It is stored by
	// name so config edits apply on restart. A from-agent spawn inherits the
	// source agent's override unless Template or Environments is set.
	Environments []string
	// IdleSuspend, when non-empty, overrides the template/defaults
	// idle_suspend_after for this spawn only (a Go duration like "24h").
	IdleSuspend string
}

// mergeEnv returns a new map combining base and overlay, with overlay winning
// on key collision. Neither input is mutated. Returns nil when both are empty
// so callers preserve the "no env" representation exactly.
func mergeEnv(base, overlay map[string]string) map[string]string {
	if len(base) == 0 && len(overlay) == 0 {
		return nil
	}
	merged := make(map[string]string, len(base)+len(overlay))
	for k, v := range base {
		merged[k] = v
	}
	for k, v := range overlay {
		merged[k] = v
	}
	return merged
}

// pruneEnv returns a copy of env with any key also defined in fresh removed.
// Used to keep a stale inherited-env layer (a worktree/from-agent spawn's
// source-agent env, or the same layer replayed at restart) from shadowing a
// key the harness's own env now defines — same semantics whether "fresh" is
// the harness env computed at spawn time or recomputed at restart time.
func pruneEnv(env, fresh map[string]string) map[string]string {
	if len(env) == 0 || len(fresh) == 0 {
		return env
	}
	pruned := make(map[string]string, len(env))
	for k, v := range env {
		if _, shadowed := fresh[k]; !shadowed {
			pruned[k] = v
		}
	}
	return pruned
}

// envLayers are the inputs to an agent launch's env, lowest precedence first.
type envLayers struct {
	harness   map[string]string // the harness adapter's own env overlay
	named     config.EnvLayer   // merged named environments, secrets unresolved
	literal   config.EnvLayer   // the template's literal env:, secrets unresolved
	inherited config.EnvLayer   // a from-agent spawn's inherited layer, raw
	spawn     map[string]string // the caller's explicit --env overrides
}

// composeEnv layers an agent's env: harness < named environments < template
// env < inherited (pruned of keys the harness env now owns) < spawn, then
// normalizes LEO_PERMISSIONS from tmpl. It is the one place the layering
// lives, so spawn, worktree spawn and restart cannot drift apart. Secret
// references resolve through x only once the layers merge, so one a higher
// layer shadows never reaches its backend; a failure is a
// *config.SecretResolutionError. secrets maps each secret-derived key to its
// reference, for the record (agentstore.Record.EnvSecrets).
func composeEnv(l envLayers, tmpl config.TemplateConfig, x config.Expander) (env map[string]string, secrets map[string]secretenv.Ref, err error) {
	return resolveLayers(tmpl, x,
		config.ValuesLayer(l.harness), l.named, l.literal,
		pruneLayer(l.inherited, l.harness), config.ValuesLayer(l.spawn),
	)
}

// launchEnvOf is the plain values of an agent's own env layers (named
// environments < template env < inherited < spawn), the harness layer
// excluded: what the harness reads to locate the user's files
// (harness.LaunchSpec.Env). Secrets stay unresolved and absent, so this
// never reaches a secret backend; the harness layer cannot feed it since the
// harness computes that layer from it.
func launchEnvOf(l envLayers) map[string]string {
	return config.MergeLayers(l.named, l.literal, l.inherited, config.ValuesLayer(l.spawn)).Values
}

// pruneLayer is l without the keys fresh defines, values and secrets alike.
func pruneLayer(l config.EnvLayer, fresh map[string]string) config.EnvLayer {
	out := config.EnvLayer{Values: pruneEnv(l.Values, fresh)}
	for k, sr := range l.Secrets {
		if _, shadowed := fresh[k]; shadowed {
			continue
		}
		if out.Secrets == nil {
			out.Secrets = map[string]config.ScopedRef{}
		}
		out.Secrets[k] = sr
	}
	return out
}

// resolveLayers merges layers, resolves the effective secrets through x and
// normalizes LEO_PERMISSIONS from tmpl.
func resolveLayers(tmpl config.TemplateConfig, x config.Expander, layers ...config.EnvLayer) (map[string]string, map[string]secretenv.Ref, error) {
	merged := config.MergeLayers(layers...)
	env, err := x.ResolveLayer(merged)
	if err != nil {
		return nil, nil, err
	}
	return applyPermissions(env, tmpl), refsOf(merged), nil
}

// withoutLaunchMode is a legacy record's stored env minus the launch mode the
// harness sets from its options. An absent key is how a mode is turned off, so
// a stored one must not be carried forward.
func withoutLaunchMode(env map[string]string) map[string]string {
	return pruneEnv(env, map[string]string{codexharness.AppServerEnv: ""})
}

// refsOf is the reference behind each of a layer's secret keys; nil when it
// has none.
func refsOf(l config.EnvLayer) map[string]secretenv.Ref {
	if len(l.Secrets) == 0 {
		return nil
	}
	out := make(map[string]secretenv.Ref, len(l.Secrets))
	for k, sr := range l.Secrets {
		out[k] = sr.Ref
	}
	return out
}

// HydrateEnv is the launch env of a record loaded from agents.json: its
// stored env plus each EnvSecrets reference resolved through x. A failure
// names the key and reference, never a value.
func HydrateEnv(rec agentstore.Record, x config.Expander) (map[string]string, error) {
	if len(rec.EnvSecrets) == 0 {
		return rec.Env, nil
	}
	return x.ResolveLayer(config.MergeLayers(config.EnvLayer{Values: rec.Env, Secrets: storedRefs(rec.EnvSecrets)}))
}

// storedRefs is a record's stored references as layer secrets, named by key
// alone: the config scope they came from is not recorded.
func storedRefs(refs map[string]secretenv.Ref) map[string]config.ScopedRef {
	if len(refs) == 0 {
		return nil
	}
	out := make(map[string]config.ScopedRef, len(refs))
	for k, ref := range refs {
		out[k] = config.ScopedRef{Scope: "env", Key: k, Ref: ref}
	}
	return out
}

// storedInherited is a record's inherited layer: InheritedEnv's values and
// InheritedSecrets' references.
func storedInherited(rec agentstore.Record) config.EnvLayer {
	return config.EnvLayer{Values: rec.InheritedEnv, Secrets: storedRefs(rec.InheritedSecrets)}
}

// templateEnvScope names a template's literal env in errors.
func templateEnvScope(template string) string {
	if template == "" {
		return "env"
	}
	return "templates." + template + ".env"
}

// inheritedFromSource is the env a from-agent spawn inherits from src: the
// explicit layers of a layered record (so named and template env are
// re-resolved for the new agent, not copied), or the stored env of a legacy
// record whose layers cannot be told apart. A key that came from a secret
// reference is inherited as that reference, never its value, so the child
// resolves it at each launch or fails like any spawn.
func inheritedFromSource(src agentstore.Record) config.EnvLayer {
	if !src.EnvLayered {
		return config.MergeLayers(config.EnvLayer{Values: withoutLaunchMode(src.Env)}, config.EnvLayer{Secrets: storedRefs(src.EnvSecrets)})
	}
	return config.MergeLayers(storedInherited(src), config.ValuesLayer(src.SpawnEnv))
}

// resolveSpawnNamed resolves the named environments a spawn runs under: the
// spec's override, else the template's, else defaults. Values are expanded by
// x; secret references stay unresolved until composeEnv. Called before any
// name reservation or clone so an unknown name or an unset variable fails
// with nothing to clean up.
func resolveSpawnNamed(cfg *config.Config, tmpl config.TemplateConfig, spec SpawnSpec, x config.Expander) (config.EnvLayer, error) {
	named, err := cfg.NamedLayer(cfg.EnvironmentNames(spec.Environments, tmpl.Environments), x)
	if err != nil {
		return config.EnvLayer{}, err
	}
	return named, cfg.ValidateEnvironmentNames(spec.Environments)
}

// Record is the public view of an agent, merging persisted metadata with live state.
// Branch + CanonicalPath are populated only for worktree agents.
//
// Deliberately carries no env: this struct is the payload of GET
// /api/agent/list, which the leo_list_agents MCP tool hands to any agent that
// asks. Agent env holds live credentials, and a listing call must not deposit
// them into a transcript. The supervisor reads env from the agentstore record
// (agentstore.Record.Env), which never crosses that boundary.
type Record struct {
	Name          string    `json:"name"`
	Template      string    `json:"template,omitempty"`
	Repo          string    `json:"repo,omitempty"`
	Workspace     string    `json:"workspace,omitempty"`
	Branch        string    `json:"branch,omitempty"`
	CanonicalPath string    `json:"canonical_path,omitempty"`
	Status        string    `json:"status,omitempty"`
	StartedAt     time.Time `json:"started_at,omitempty"`
	// SpawnedAt is when the agent was first created (agentstore.Record.SpawnedAt).
	// StartedAt moves with every restart; this does not. A pointer so
	// omitempty drops it for a record with no recorded spawn time.
	SpawnedAt *time.Time `json:"spawned_at,omitempty"`
	Restarts  int        `json:"restarts,omitempty"`
	// Environments mirrors agentstore.Record.Environments: the names the agent
	// was given at spawn or by set-environment. Names are not secrets (their
	// values are, and stay off this struct).
	Environments []string `json:"environments,omitempty"`
	// StoppedReason mirrors agentstore.Record.StoppedReason: non-empty only
	// for a Status=="stopped" record the SYSTEM left behind after a failed
	// boot-time restore (see internal/service/agents.go markFailedRestore).
	// Empty for a live/suspended record or a genuinely user-stopped one.
	// RestartAll uses this to decide which "stopped" records are actually
	// recoverable and should be retried rather than permanently skipped.
	StoppedReason string `json:"stopped_reason,omitempty"`
	// WakeOnMessage mirrors agentstore.Record.WakeOnMessage: only meaningful
	// when Status=="stopped". true means an inbound message may auto-start
	// this agent again (an idle sweep, or a manual stop that requested it);
	// false means it stays dormant until an operator runs Start explicitly.
	WakeOnMessage bool `json:"wake_on_message,omitempty"`
	// MovedTo mirrors agentstore.Record.MovedTo: the host a stopped agent was
	// moved to. Its Status stays "stopped".
	MovedTo string `json:"moved_to,omitempty"`
	// MovedAt mirrors agentstore.Record.MovedAt: when MovedTo was set.
	MovedAt *time.Time `json:"moved_at,omitempty"`
	// Bridge is a live claude agent's leo bridge: BridgeConnected or
	// BridgeAbsent. Empty for other harnesses and stopped agents.
	Bridge string `json:"bridge,omitempty"`
	// BridgePending counts the commands queued for an absent bridge: they
	// wait for its mod to connect, and keep the idle sweep from suspending
	// the agent (that would drop them). Zero while connected.
	BridgePending int `json:"bridge_pending,omitempty"`
	// ManualAppearance mirrors agentstore.Record.Appearance, the agent's
	// hand-set emoji and color. It stays off this JSON: observers read the
	// resolved appearance on the observability wire instead.
	ManualAppearance *agentstore.Appearance `json:"-"`
	// Brief mirrors agentstore.Record.Brief, the agent's own summary of its
	// work. Off this JSON like ManualAppearance: observers read it on the
	// observability wire, where it is gated and redacted.
	Brief *brief.Brief `json:"-"`
}

// Bridge statuses reported in Record.Bridge.
const (
	BridgeConnected = "connected"
	BridgeAbsent    = "absent"
)

// BridgeStatus is a live agent's leo bridge as List reports it: State is
// Record.Bridge, Pending Record.BridgePending.
type BridgeStatus struct {
	State   string
	Pending int
}

// BridgeSummary is r's bridge as the agent list and doctor show it: the
// status, and for an absent bridge with commands queued, how many, so an
// agent stuck waiting on its mod is not silent.
func (r Record) BridgeSummary() string {
	if r.Bridge == BridgeAbsent && r.BridgePending > 0 {
		return fmt.Sprintf("%s, %d pending", r.Bridge, r.BridgePending)
	}
	return r.Bridge
}

// DeleteOptions tunes Manager.Delete.
type DeleteOptions struct {
	// Force removes the worktree even when dirty, and deletes the branch even
	// when it is not fully merged.
	Force bool
	// DeleteBranch removes the local branch after the worktree is gone. No-op
	// for worktrees whose branch was the repo's default.
	DeleteBranch bool
}

// StopOptions tunes Manager.Stop.
type StopOptions struct {
	// WakeOnMessage carries intent, not state: true lets a subsequent inbound
	// message (routed channel message, or a persistent task's ensure-exists
	// delivery) auto-start the agent again; false leaves it dormant until an
	// operator runs Start explicitly. The idle sweep passes true; an
	// operator-initiated stop passes false.
	WakeOnMessage bool
}

// Spawn resolves a template + repo into a running agent.
//
// With an empty Branch, Spawn runs today's shared-workspace flow: a single
// clone under the template workspace is reused across every agent on that
// repo.
//
// With a non-empty Branch, Spawn creates a dedicated git worktree under
// <baseWorkspace>/.worktrees/<repo-short>/<branch-slug> checked out on Branch,
// and names the agent leo-<template>-<owner>-<repo>-<branch-slug>. Fetch and
// worktree creation happen *before* the supervisor spawn — if they fail, no
// agent is registered and no record is written.
//
// The persistence write happens only after a successful supervisor spawn, so a
// failed spawn never leaves orphaned records. A failed agentstore.Save is
// logged (agent is already running and we don't want to tear it down for a
// best-effort persistence op) and results in a missing restore entry on next
// daemon start.
func (m *Manager) Spawn(ctx context.Context, spec SpawnSpec) (Record, error) {
	// Every entry point spawns through here, so a hostile or tmux-unsafe name
	// ("../x", "a:b") is refused before any reservation or filesystem work.
	if spec.Name != "" {
		if _, err := NormalizeAgentName(spec.Name); err != nil {
			return Record{}, err
		}
	}
	cfg, err := m.cfgLoader()
	if err != nil {
		return Record{}, fmt.Errorf("loading config: %w", err)
	}
	if len(spec.Environments) == 0 {
		spec.Environments = nil // empty means "no override", never "no environments"
	}
	if spec.Workspace != "" {
		if spec.Repo != "" || spec.Branch != "" || spec.FromAgent != "" {
			return Record{}, &WorkspaceError{Code: CodeWorkspaceWithRepo, Message: "workspace cannot be combined with repo, branch or from_agent"}
		}
		resolved, err := ResolveLocalWorkspace(spec.Workspace)
		if err != nil {
			return Record{}, err
		}
		spec.Workspace = resolved
	}
	if spec.FromAgent != "" {
		if spec.Repo != "" {
			return Record{}, fmt.Errorf("from-agent spawn derives the repo from the source agent; do not set it")
		}
		return m.spawnFromAgent(ctx, cfg, spec)
	}
	tmpl, err := lookupTemplate(cfg, spec.Template)
	if err != nil {
		return Record{}, err
	}
	return m.spawnResolved(ctx, cfg, tmpl, spec)
}

// SpawnFromTemplate spawns a repo-less agent named `name` directly from an
// already-resolved TemplateConfig, skipping the cfg.Templates[...] lookup
// Spawn performs. Used by the daemon's ensure-exists task-delivery path
// (internal/daemon/ensure.go) for persistent tasks with an implicit target —
// config.ResolveTaskTarget synthesizes tmpl from the task's own fields rather
// than a named config template, so there is nothing to look up.
func (m *Manager) SpawnFromTemplate(ctx context.Context, name string, tmpl config.TemplateConfig) (Record, error) {
	if name == "" {
		return Record{}, fmt.Errorf("name is required")
	}
	cfg, err := m.cfgLoader()
	if err != nil {
		return Record{}, fmt.Errorf("loading config: %w", err)
	}
	return m.spawnResolved(ctx, cfg, tmpl, SpawnSpec{Template: name, Name: name})
}

// spawnResolved is the shared post-template-lookup body for Spawn and
// SpawnFromTemplate: validate, then route to the worktree or shared-workspace
// flow.
func (m *Manager) spawnResolved(ctx context.Context, cfg *config.Config, tmpl config.TemplateConfig, spec SpawnSpec) (Record, error) {
	if spec.Branch != "" && spec.Repo == "" {
		return Record{}, fmt.Errorf("--worktree requires a repo")
	}
	if spec.Repo != "" {
		if err := ValidateRepo(spec.Repo); err != nil {
			return Record{}, err
		}
	}

	if spec.Branch != "" {
		return m.spawnWorktree(ctx, cfg, tmpl, spec)
	}
	return m.spawnShared(cfg, tmpl, spec)
}

// Live reports whether name is a currently running (supervised) agent.
// Live reports whether name is a currently supervised ephemeral agent whose
// process is up or coming up. "running" and "starting" both count: the
// injector readiness-probes before delivering, so it's safe (and desirable)
// to treat a still-booting agent as a valid injection target rather than
// falsely reporting "not live" and triggering a redundant spawn/resume.
// "restarting" and "stopped" do not count — there is no process to inject
// into yet.
func (m *Manager) Live(name string) bool {
	info, ok := m.sup.EphemeralAgents()[name]
	if !ok {
		return false
	}
	return info.Status == "running" || info.Status == "starting"
}

// Stopped reports whether name has a persisted agentstore record marked
// Stopped (dormant) and is not currently live. Config/store load failures are
// treated as "not stopped" — callers fall through to their own not-found/spawn
// handling, which is the safe default when state can't be read.
func (m *Manager) Stopped(name string) bool {
	if m.Live(name) {
		return false
	}
	cfg, err := m.cfgLoader()
	if err != nil {
		return false
	}
	stored, err := agentstore.Load(agentstore.FilePath(cfg.HomePath))
	if err != nil {
		return false
	}
	rec, ok := stored[name]
	return ok && rec.Stopped
}

// Known reports whether name exists in some state other than live-and-running
// or dormant: listed by the supervisor with another status (restoring, crash
// backoff), or persisted in the agentstore without being stopped (not yet
// re-supervised). It returns that status. Unreadable state reads as unknown.
func (m *Manager) Known(name string) (string, bool) {
	if info, ok := m.sup.EphemeralAgents()[name]; ok {
		return info.Status, true
	}
	cfg, err := m.cfgLoader()
	if err != nil {
		return "", false
	}
	stored, err := agentstore.Load(agentstore.FilePath(cfg.HomePath))
	if err != nil {
		return "", false
	}
	if rec, ok := stored[name]; ok && !rec.Stopped {
		return "not supervised", true
	}
	return "", false
}

// Wakeable reports whether name has a persisted, dormant agentstore record
// with WakeOnMessage=true — the one signal that permits an inbound message
// (routed channel message, or a persistent task's ensure-exists delivery) to
// auto-start it via Start. A record that is dormant but WakeOnMessage=false
// (an operator-initiated stop) must never be woken this way; callers needing
// that distinction should also check Stopped. Config/store load failures are
// treated as "not wakeable" — the safe default when state can't be read.
func (m *Manager) Wakeable(name string) bool {
	if m.Live(name) {
		return false
	}
	cfg, err := m.cfgLoader()
	if err != nil {
		return false
	}
	stored, err := agentstore.Load(agentstore.FilePath(cfg.HomePath))
	if err != nil {
		return false
	}
	rec, ok := stored[name]
	return ok && rec.Stopped && rec.WakeOnMessage && !rec.Moved() && rec.MovePending == nil
}

// spawnShared is the non-worktree flow. Workspace resolution may do a network
// clone via `gh repo clone`, so we reserve the agent name first to reject
// concurrent spawns of the same name without doing the clone twice.
func (m *Manager) spawnShared(cfg *config.Config, tmpl config.TemplateConfig, spec SpawnSpec) (Record, error) {
	named, err := resolveSpawnNamed(cfg, tmpl, spec, m.env)
	if err != nil {
		return Record{}, err
	}
	literal, err := m.env.LiteralLayer(templateEnvScope(spec.Template), tmpl.Env)
	if err != nil {
		return Record{}, fmt.Errorf("template %q: %w", spec.Template, err)
	}
	baseName := DeriveSharedAgentName(spec.Template, spec.Repo, spec.Name)
	agentName, err := m.reserveUniqueName(baseName)
	if err != nil {
		return Record{}, err
	}
	released := false
	release := func() {
		if !released {
			m.sup.ReleaseAgent(agentName)
			released = true
		}
	}
	defer release()
	if err := m.checkNoStaleMail(agentName); err != nil {
		return Record{}, err
	}

	workspace := spec.Workspace // already validated by Spawn
	if workspace == "" {
		workspace, _, err = ResolveWorkspace(tmpl, spec.Template, spec.Repo, agentName)
		if err != nil {
			return Record{}, err
		}
	}
	// Backstop for every spawn path (repo ".", explicit overrides, ...). Only
	// spawns are refused; restore/start of existing records are untouched.
	if err := CheckNotSharedRoot(workspace); err != nil {
		return Record{}, err
	}

	harnessName := cfg.TemplateHarness(tmpl)
	isClaude := harnessName == "" || harnessName == "claude"

	// A claude opening prompt never rides BuildTemplateArgs' literal trailing
	// positional (see resolveOpeningPrompt); other harnesses keep the prompt
	// as-is and deliver it via their tmux-TUI driver's post-launch injection.
	promptForArgs := spec.Prompt
	var openingBriefID string
	if isClaude {
		var err error
		openingBriefID, err = resolveOpeningPrompt(cfg, agentName, spec.Prompt, m.openingPromptLimit())
		if err != nil {
			return Record{}, err
		}
		promptForArgs = ""
	}

	sessionID := session.NewID()
	layers := envLayers{named: named, literal: literal, spawn: spec.Env}
	claudeArgs, harnessEnv := BuildTemplateArgs(cfg, tmpl, agentName, workspace, promptForArgs, m.webToken, m.leoMCP, launchEnvOf(layers))
	openingPrompt := ""
	// storedSessionID seeds agentstore.Record.SessionID, which the tmux-TUI
	// driver's SessionIDStore (agent.NewAgentIDs) reads back via IDs.Get() to
	// decide whether this is a brand-new session (Start's opening-prompt
	// precondition is Get()=="") or a resume. Claude's sessionID is a
	// leo-generated --session-id it hands claude on the command line, so it
	// is genuinely "already assigned" from claude's perspective — storing it
	// is correct. A non-claude harness has never talked to its own rollout/
	// session yet at this point (the driver discovers that id post-hoc, after
	// the opening prompt is injected and the first turn runs), so seeding
	// this field with the same leo-generated uuid would make IDs.Get()
	// falsely non-empty and skip the opening-prompt injection entirely.
	storedSessionID := ""
	if isClaude {
		claudeArgs = append(claudeArgs, "--session-id", sessionID)
		storedSessionID = sessionID
	} else {
		openingPrompt = spec.Prompt
	}
	webPort := strconv.Itoa(cfg.WebPort())
	layers.harness = harnessEnv
	env, secrets, err := composeEnv(layers, tmpl, m.env)
	if err != nil {
		return Record{}, err
	}

	idleStr := ""
	if d := cfg.ResolveIdleSuspend(tmpl, spec.IdleSuspend); d > 0 {
		idleStr = d.String()
	}

	// The agentstore record is persisted BEFORE the supervisor spawn (not
	// after, as the claude-only flow historically did). A non-claude
	// harness's tmux-TUI driver injects the opening prompt and starts
	// post-hoc session-id discovery from inside the supervise goroutine
	// almost immediately after spawn, and that discovery's SessionIDStore
	// (agentOrProcessIDs) picks agentstore-backed persistence only when a
	// record already exists for this name — save-after-spawn lost that race
	// essentially every time, silently stashing the freshly discovered id
	// under a throwaway "process:<name>" session-store key instead of the
	// agent's own record, which then made every subsequent restart think it
	// had no prior session and start over. Saving first closes that window.
	// A failed spawn now rolls the record back so a dead agent never leaves
	// an orphaned entry behind (matches the pre-existing worktree-flow
	// rollback further down this file).
	if err := agentstore.Save(cfg.HomePath, agentstore.Record{
		Name:             agentName,
		Template:         spec.Template,
		Repo:             spec.Repo,
		Workspace:        workspace,
		ClaudeArgs:       claudeArgs,
		SessionID:        storedSessionID,
		Env:              env,
		EnvSecrets:       secrets,
		SpawnEnv:         spec.Env,
		Environments:     spec.Environments,
		EnvLayered:       true,
		WebPort:          webPort,
		SpawnedAt:        time.Now(),
		IdleSuspendAfter: idleStr,
		Harness:          harnessName,
		OpeningBriefID:   openingBriefID,
	}); err != nil {
		log.Printf("agent %q: agentstore.Save failed before spawn: %v — agent will not be restored on daemon restart", agentName, err)
	}

	if err := m.sup.SpawnAgent(SpawnRequest{
		Name:           agentName,
		ClaudeArgs:     claudeArgs,
		WorkDir:        workspace,
		Env:            env,
		EnvSecrets:     secrets,
		WebPort:        webPort,
		WebToken:       m.webToken,
		Harness:        harnessName,
		OpeningPrompt:  openingPrompt,
		OpeningBriefID: openingBriefID,
	}); err != nil {
		agentstore.Remove(cfg.HomePath, agentName)
		return Record{}, fmt.Errorf("spawning agent: %w", err)
	}
	// SpawnAgent consumed the reservation on success; suppress the deferred release.
	released = true

	rec := Record{
		Name:      agentName,
		Template:  spec.Template,
		Repo:      spec.Repo,
		Workspace: workspace,
		Status:    "starting",
		StartedAt: time.Now(),
	}
	m.notifyCreated(rec, spec)
	return rec, nil
}

// worktreeSpawnParams carries what spawnWorktreeCore needs beyond the
// SpawnSpec: how to obtain the canonical repo, how to lay out the worktree,
// and what to persist/inherit. Two producers exist — spawnWorktree
// (owner/repo mode) and spawnFromAgent (existing-agent mode).
type worktreeSpawnParams struct {
	// baseName is the derived agent name before -2/-3 collision suffixing.
	baseName string
	// canonical returns the canonical repo path. Called after the agent name
	// is reserved so slow work (cloning) never races a concurrent spawn.
	canonical func() (string, error)
	// layout computes the worktree layout given the canonical path.
	layout func(canonical string) (WorktreeLayout, error)
	// fetch controls whether origin is fetched before the worktree add.
	// False when the canonical has no origin remote.
	fetch bool
	// repo is persisted as the record's Repo. May be empty or a bare name
	// for from-agent spawns.
	repo string
	// inheritEnv is merged between tmpl.Env and spec.Env, minus any key the
	// freshly computed harness env defines — stale harness values from a
	// source agent's record must not leak into the new agent.
	inheritEnv config.EnvLayer
}

func (m *Manager) spawnWorktree(ctx context.Context, cfg *config.Config, tmpl config.TemplateConfig, spec SpawnSpec) (Record, error) {
	if !strings.Contains(spec.Repo, "/") {
		return Record{}, ErrWorktreeRequiresSlash
	}
	base := BaseWorkspace(tmpl)
	baseName, err := DeriveWorktreeAgentName(spec.Template, spec.Repo, spec.Branch, spec.Name)
	if err != nil {
		return Record{}, err
	}
	return m.spawnWorktreeCore(ctx, cfg, tmpl, spec, worktreeSpawnParams{
		baseName:  baseName,
		canonical: func() (string, error) { return EnsureCanonical(base, spec.Repo) },
		layout: func(canonical string) (WorktreeLayout, error) {
			return ResolveWorktreeLayout(base, canonical, spec.Template, spec.Repo, spec.Branch, spec.Name)
		},
		fetch: true,
		repo:  spec.Repo,
	})
}

// lookupStored returns the raw agentstore record for query, trying the query
// verbatim and its normalized form. Mirrors resolveStored but returns the
// stored record (env, canonical path) rather than the public Record view.
func lookupStored(homePath, query string) (agentstore.Record, bool) {
	stored, err := agentstore.Load(agentstore.FilePath(homePath))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return agentstore.Record{}, false
	}
	candidates := []string{strings.TrimSpace(query)}
	if norm, err := NormalizeAgentName(query); err == nil {
		candidates = append(candidates, norm)
	}
	for _, name := range candidates {
		if rec, ok := stored[name]; ok {
			if rec.Name == "" {
				rec.Name = name
			}
			return rec, true
		}
	}
	return agentstore.Record{}, false
}

// spawnFromAgent spawns a worktree agent derived from an existing agent's
// record. Unlike spawnWorktree there is no owner/repo requirement: the
// source agent's workspace (or its canonical, for worktree sources) is the
// git canonical, fetch is skipped for remoteless repos, and new branches on
// remoteless repos fall back to HEAD as their base ref.
func (m *Manager) spawnFromAgent(ctx context.Context, cfg *config.Config, spec SpawnSpec) (Record, error) {
	if spec.Branch == "" {
		return Record{}, fmt.Errorf("worktree spawn requires a branch name")
	}
	src, ok := lookupStored(cfg.HomePath, spec.FromAgent)
	if !ok {
		return Record{}, fmt.Errorf("%w: %q (run 'leo agent list')", ErrSourceAgentNotFound, spec.FromAgent)
	}
	srcTmpl, err := cfg.LookupTemplate(src.Template)
	if err != nil {
		var unknown *config.UnknownEntryError
		if errors.As(err, &unknown) {
			return Record{}, fmt.Errorf("template %q (from agent %q) not found", src.Template, src.Name)
		}
		return Record{}, fmt.Errorf("agent %q: %w", src.Name, err)
	}
	canonical := src.CanonicalPath
	if canonical == "" {
		canonical = src.Workspace
	}
	if _, err := os.Stat(filepath.Join(canonical, ".git")); err != nil {
		return Record{}, fmt.Errorf("%w: %s", ErrSourceNotGitRepo, canonical)
	}
	hasOrigin := git.HasOrigin(ctx, canonical)
	if !hasOrigin && spec.Base == "" {
		// AddWorktreeForBranch resolves origin's default branch when no base
		// is given; remoteless repos have no origin, so branch off HEAD.
		spec.Base = "HEAD"
	}

	// runTmpl is the template that actually builds the new agent: the source
	// template by default, or the caller's --template override. The base
	// workspace (worktree placement) always stays derived from the SOURCE
	// template so an override with a different pinned workspace doesn't
	// relocate the worktree away from the source agent's other worktrees.
	runTmpl := srcTmpl
	runTmplName := src.Template
	inheritEnv := inheritedFromSource(src)
	if spec.Environments == nil && spec.Template == "" {
		spec.Environments = src.Environments
	}
	if spec.Template != "" {
		t, err := lookupTemplate(cfg, spec.Template)
		if err != nil {
			return Record{}, err
		}
		runTmpl = t
		runTmplName = spec.Template
		inheritEnv = config.EnvLayer{} // override template: do not inherit the source agent's env
	}
	spec.Template = runTmplName

	base := BaseWorkspace(srcTmpl)
	layout, err := ResolveAgentWorktreeLayout(base, canonical, src.Name, spec.Branch, spec.Name)
	if err != nil {
		return Record{}, err
	}
	return m.spawnWorktreeCore(ctx, cfg, runTmpl, spec, worktreeSpawnParams{
		baseName:  layout.AgentName,
		canonical: func() (string, error) { return canonical, nil },
		layout: func(string) (WorktreeLayout, error) {
			return ResolveAgentWorktreeLayout(base, canonical, src.Name, spec.Branch, spec.Name)
		},
		fetch:      hasOrigin,
		repo:       src.Repo,
		inheritEnv: inheritEnv,
	})
}

// spawnWorktreeCore implements the worktree flow. Ordering matters:
//
//  1. Reserve the agent name atomically with the supervisor so concurrent
//     spawns of the same name fail fast instead of racing through fetch and
//     worktree add.
//  2. Ensure canonical clone + compute layout (needs canonical for path).
//  3. Fetch origin.
//  4. git worktree add.
//  5. Supervisor spawn (consumes the reservation).
//  6. Persist to agentstore.
//
// Any failure before step 5 releases the reservation and, if step 4 already
// succeeded, removes the worktree so disk state stays consistent.
func (m *Manager) spawnWorktreeCore(ctx context.Context, cfg *config.Config, tmpl config.TemplateConfig, spec SpawnSpec, p worktreeSpawnParams) (Record, error) {
	named, err := resolveSpawnNamed(cfg, tmpl, spec, m.env)
	if err != nil {
		return Record{}, err
	}
	literal, err := m.env.LiteralLayer(templateEnvScope(spec.Template), tmpl.Env)
	if err != nil {
		return Record{}, fmt.Errorf("template %q: %w", spec.Template, err)
	}
	agentName, err := m.reserveUniqueName(p.baseName)
	if err != nil {
		return Record{}, err
	}
	released := false
	release := func() {
		if !released {
			m.sup.ReleaseAgent(agentName)
			released = true
		}
	}
	defer release()
	if err := m.checkNoStaleMail(agentName); err != nil {
		return Record{}, err
	}

	canonical, err := p.canonical()
	if err != nil {
		return Record{}, err
	}

	layout, err := p.layout(canonical)
	if err != nil {
		return Record{}, err
	}
	layout.AgentName = agentName
	if err := CheckNotSharedRoot(layout.WorktreePath); err != nil {
		return Record{}, err
	}

	if p.fetch {
		fetchCtx, cancel := context.WithTimeout(ctx, gitFetchTimeout)
		defer cancel()
		if err := git.Fetch(fetchCtx, canonical); err != nil {
			return Record{}, fmt.Errorf("fetching origin: %w", err)
		}
	}

	if err := AddWorktreeForBranch(ctx, canonical, layout.WorktreePath, layout.Branch, spec.Base); err != nil {
		return Record{}, err
	}
	worktreeCreated := true

	// rollbackWorktree removes the worktree created above so disk state stays
	// consistent with the supervisor whenever a step after worktree creation
	// fails. Declared here (rather than just before its first historical use
	// further down) so the opening-prompt resolution below — which can fail
	// on an oversized prompt — rolls back the worktree exactly like every
	// other failure after AddWorktreeForBranch.
	rollbackWorktree := func() {
		if !worktreeCreated {
			return
		}
		rmCtx, rmCancel := context.WithTimeout(context.Background(), gitFetchTimeout)
		if rbErr := git.RemoveWorktree(rmCtx, canonical, layout.WorktreePath, true); rbErr != nil {
			log.Printf("spawn rollback: git worktree remove failed for %s: %v", layout.WorktreePath, rbErr)
		}
		rmCancel()
	}

	harnessName := cfg.TemplateHarness(tmpl)
	isClaude := harnessName == "" || harnessName == "claude"

	// See the identical resolveOpeningPrompt comment in spawnShared.
	promptForArgs := spec.Prompt
	var openingBriefID string
	if isClaude {
		var err error
		openingBriefID, err = resolveOpeningPrompt(cfg, layout.AgentName, spec.Prompt, m.openingPromptLimit())
		if err != nil {
			rollbackWorktree()
			return Record{}, err
		}
		promptForArgs = ""
	}

	sessionID := session.NewID()
	layers := envLayers{named: named, literal: literal, inherited: p.inheritEnv, spawn: spec.Env}
	claudeArgs, harnessEnv := BuildTemplateArgs(cfg, tmpl, layout.AgentName, layout.WorktreePath, promptForArgs, m.webToken, m.leoMCP, launchEnvOf(layers))
	openingPrompt := ""
	// See the identical storedSessionID comment in spawnShared: a non-claude
	// harness must NOT have its agentstore SessionID pre-seeded, or its
	// tmux-TUI driver's opening-prompt precondition (IDs.Get()=="") is
	// falsely non-empty and the opening prompt never gets injected.
	storedSessionID := ""
	if isClaude {
		claudeArgs = append(claudeArgs, "--session-id", sessionID)
		storedSessionID = sessionID
	} else {
		openingPrompt = spec.Prompt
	}
	webPort := strconv.Itoa(cfg.WebPort())
	// p.inheritEnv is stored on the record RAW (unpruned) as InheritedEnv, so
	// a config-aware restart can re-prune it against the harness env computed
	// at restart time instead of replaying this spawn-time snapshot — a
	// harness env key that didn't exist yet at spawn time must still be able
	// to win on restart. spec.Env is stored separately as SpawnEnv: explicit
	// --env overrides always win, including over harness env, matching
	// spawnShared's layering (mergeEnv(harnessEnv, tmpl.Env) as the base,
	// caller env as the top overlay).
	layers.harness = harnessEnv
	env, secrets, err := composeEnv(layers, tmpl, m.env)
	if err != nil {
		rollbackWorktree()
		return Record{}, err
	}

	idleStr := ""
	if d := cfg.ResolveIdleSuspend(tmpl, spec.IdleSuspend); d > 0 {
		idleStr = d.String()
	}

	// Persist before spawning — see the identical comment in spawnShared for
	// why order matters here (a non-claude harness's tmux-TUI driver injects
	// the opening prompt and starts session-id discovery, both reading back
	// the just-saved record's SessionIDStore, from inside the supervise
	// goroutine almost immediately after spawn).
	if err := agentstore.Save(cfg.HomePath, agentstore.Record{
		Name:             layout.AgentName,
		Template:         spec.Template,
		Repo:             p.repo,
		Workspace:        layout.WorktreePath,
		Branch:           layout.Branch,
		CanonicalPath:    canonical,
		ClaudeArgs:       claudeArgs,
		SessionID:        storedSessionID,
		Env:              env,
		EnvSecrets:       secrets,
		SpawnEnv:         spec.Env,
		InheritedEnv:     p.inheritEnv.Values,
		InheritedSecrets: refsOf(p.inheritEnv),
		Environments:     spec.Environments,
		EnvLayered:       true,
		WebPort:          webPort,
		SpawnedAt:        time.Now(),
		IdleSuspendAfter: idleStr,
		Harness:          harnessName,
		OpeningBriefID:   openingBriefID,
	}); err != nil {
		log.Printf("agent %q: agentstore.Save failed before spawn: %v — agent will not be restored on daemon restart", layout.AgentName, err)
	}

	if err := m.sup.SpawnAgent(SpawnRequest{
		Name:           layout.AgentName,
		ClaudeArgs:     claudeArgs,
		WorkDir:        layout.WorktreePath,
		Env:            env,
		EnvSecrets:     secrets,
		WebPort:        webPort,
		WebToken:       m.webToken,
		Harness:        harnessName,
		OpeningPrompt:  openingPrompt,
		OpeningBriefID: openingBriefID,
	}); err != nil {
		// Reservation protected the name, so a collision here means the
		// supervisor state changed unexpectedly (e.g. concurrent restore).
		// Roll back the worktree AND the just-written record so disk matches
		// supervisor state.
		rollbackWorktree()
		agentstore.Remove(cfg.HomePath, layout.AgentName)
		return Record{}, fmt.Errorf("spawning agent: %w", err)
	}
	// SpawnAgent consumed the reservation on success.
	released = true

	rec := Record{
		Name:          layout.AgentName,
		Template:      spec.Template,
		Repo:          p.repo,
		Workspace:     layout.WorktreePath,
		Branch:        layout.Branch,
		CanonicalPath: canonical,
		Status:        "starting",
		StartedAt:     time.Now(),
	}
	m.notifyCreated(rec, spec)
	return rec, nil
}

// reserveUniqueName atomically reserves the first available variant of name
// with the supervisor, appending -2, -3, ... on collision. The caller owns
// the returned reservation and must either pass it to SpawnAgent (which
// consumes it) or call sup.ReleaseAgent on failure.
func (m *Manager) reserveUniqueName(name string) (string, error) {
	if err := m.sup.ReserveAgent(name); err == nil {
		return name, nil
	}
	for i := 2; i < maxNameReservationAttempts; i++ {
		candidate := fmt.Sprintf("%s-%d", name, i)
		if err := m.sup.ReserveAgent(candidate); err == nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("could not reserve a unique name for %q after %d attempts", name, maxNameReservationAttempts)
}

// List returns ephemeral agents merged with persisted metadata. Running agents
// always appear; every dormant record also appears with status "stopped" —
// unlike the pre-one-dormant-state behavior, a stopped shared-workspace agent
// stays visible (and deletable) exactly like a stopped worktree agent, since
// Stop no longer deletes its record.
func (m *Manager) List() []Record {
	live := m.sup.EphemeralAgents()

	var stored map[string]agentstore.Record
	if cfg, err := m.cfgLoader(); err == nil {
		if records, err := agentstore.Load(agentstore.FilePath(cfg.HomePath)); err == nil {
			stored = records
		}
	}

	out := make([]Record, 0, len(live)+len(stored))
	seen := make(map[string]struct{}, len(live))

	for name, state := range live {
		r := Record{
			Name:      name,
			Status:    state.Status,
			StartedAt: state.StartedAt,
			Restarts:  state.Restarts,
		}
		if m.bridgeStatus != nil {
			st := m.bridgeStatus(name)
			r.Bridge, r.BridgePending = st.State, st.Pending
		}
		mergeStored(&r, stored)
		out = append(out, r)
		seen[name] = struct{}{}
	}

	for name, rec := range stored {
		if _, alive := seen[name]; alive {
			continue
		}
		out = append(out, Record{
			Name:          name,
			Template:      rec.Template,
			Repo:          rec.Repo,
			Workspace:     rec.Workspace,
			Branch:        rec.Branch,
			CanonicalPath: rec.CanonicalPath,
			Environments:  rec.Environments,
			Status:        m.notLiveStatus(rec),
			StartedAt:     rec.SpawnedAt,
			SpawnedAt:     spawnedAtPtr(rec),
			StoppedReason: rec.StoppedReason,
			WakeOnMessage: rec.WakeOnMessage,
			MovedTo:       rec.MovedTo,
			MovedAt:       rec.MovedAt,

			ManualAppearance: rec.Appearance,
			Brief:            rec.Brief,
		})
	}
	// Sort by name for a stable order: `out` is assembled by ranging over the
	// live and stored maps, whose iteration order is randomized, so without this
	// the list reshuffles on every refresh/suspend/resume.
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Stop kills the agent's tmux session and marks it dormant. The record —
// whatever its workspace type, shared or worktree — is ALWAYS kept, with
// Stopped=true and WakeOnMessage set from opts; this is the inversion of the
// old behavior that deleted a shared-workspace agent's record outright.
// Deletion is a separate, explicit act (see Delete).
//
// Stop is idempotent: calling it again on an already-dormant agent just
// updates WakeOnMessage to the newly requested value.
//
// A dormant (or otherwise dead) agent has no supervised process, so StopAgent
// would return "not found". Stop only calls StopAgent when the agent is
// actually live and otherwise falls straight through to the record update. A
// name that is neither live nor persisted is a real "not found".
func (m *Manager) Stop(name string, opts StopOptions) error {
	if err := m.stop(name, opts); err != nil {
		return err
	}
	// A suspend (WakeOnMessage) is not an end: the agent wakes for its next
	// message, so what waits on it keeps waiting.
	if !opts.WakeOnMessage {
		m.notifyGone(name)
	}
	return nil
}

func (m *Manager) stop(name string, opts StopOptions) error {
	_, live := m.sup.EphemeralAgents()[name]
	if live {
		if err := m.sup.StopAgent(name, opts.WakeOnMessage); err != nil {
			return err
		}
	}

	// Config/store failures are swallowed only when the process was live: it's
	// already been killed, so cleanup is best-effort (a parse error leaves the
	// record for a later Stop/Delete to surface). When the agent is NOT live,
	// the record lookup is the whole operation — a failure there must be
	// reported, not silently treated as success.
	cfg, err := m.cfgLoader()
	if err != nil {
		if live {
			return nil
		}
		return fmt.Errorf("loading config to stop agent %q: %w", name, err)
	}
	// Deliberately does NOT remove this agent's opening-prompt brief file (if
	// any): Reset replays the record's OpeningBriefID verbatim (see
	// resolveOpeningPrompt), so a stop-then-reset must still find it. Delete
	// is the one path that removes it for good.
	stored, err := agentstore.Load(agentstore.FilePath(cfg.HomePath))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		if live {
			return nil
		}
		return fmt.Errorf("loading agentstore to stop agent %q: %w", name, err)
	}
	rec, ok := stored[name]
	if !ok {
		if !live {
			// Nothing to stop: not running and never persisted (or the store
			// file is missing, which stored=nil already reflects).
			return fmt.Errorf("agent %q not found", name)
		}
		// Live but record-less (a legitimate shared, unpersisted agent) — the
		// process is already killed and there is no record to mark dormant.
		return nil
	}
	rec.Stopped = true
	rec.WakeOnMessage = opts.WakeOnMessage
	if saveErr := agentstore.Save(cfg.HomePath, rec); saveErr != nil {
		log.Printf("agent %q stopped but marking Stopped=true failed: %v — agent may be resurrected on daemon restart", name, saveErr)
	}
	m.announceStoppedIfNotLive(live, name, opts.WakeOnMessage)
	return nil
}

// announceStoppedIfNotLive publishes agent_stopped for a Stop that was
// satisfied purely against the agentstore (the agent was already dormant or
// otherwise not live, so sup.StopAgent — and the publish inside it — was
// never called; see Stop's doc comment). When live is true, sup.StopAgent
// already published this event (with the same wakeOnMessage value), so this
// is a deliberate no-op to avoid a duplicate.
func (m *Manager) announceStoppedIfNotLive(live bool, name string, wakeOnMessage bool) {
	if live {
		return
	}
	m.publish(observe.Event{
		Type: observe.EventAgentStopped,
		Payload: &observe.AgentStoppedPayload{
			Agent:         name,
			WakeOnMessage: wakeOnMessage,
		},
	})
}

// Start clears an agent's dormant flags and respawns it, rejoining its prior
// claude session via --resume. Returns ErrAgentAlreadyRunning if the agent is
// currently live, and ErrAgentNotStopped if it has a persisted record that is
// not dormant. Errors with ErrNotFound when name has no persisted record.
//
// Mirrors RestoreAgents' resume logic: prefer the newest jsonl in the
// workspace over the stored SessionID (catches /clear sessions the store never
// saw), then spawn with ResumeArgs and clear Stopped/StoppedReason/
// WakeOnMessage. The stored ClaudeArgs are left untouched (still carrying
// --session-id); a future restore rebuilds resume args from them + the
// SessionID, matching existing behavior.
func (m *Manager) Start(name string) error {
	// Resolve first so shorthand/fuzzy queries reach a dormant record — Start
	// used to require the exact stored name, which silently broke `leo agent
	// start <shorthand>` once Resolve stopped matching dormant agents.
	resolved, err := m.Resolve(name)
	if err != nil {
		return err
	}
	name = resolved.Name

	if _, live := m.sup.EphemeralAgents()[name]; live {
		return fmt.Errorf("%w: %q", ErrAgentAlreadyRunning, name)
	}

	cfg, err := m.cfgLoader()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	stored, err := agentstore.Load(agentstore.FilePath(cfg.HomePath))
	if err != nil {
		return fmt.Errorf("loading agentstore: %w", err)
	}
	rec, ok := stored[name]
	if !ok {
		return &ErrNotFound{Query: name}
	}
	if err := m.checkMovable(rec); err != nil {
		return err
	}
	if !rec.Stopped {
		if m.restoring() {
			return fmt.Errorf("%w: %q", ErrDaemonRestoring, name)
		}
		return fmt.Errorf("%w: %q", ErrAgentNotStopped, name)
	}

	// The jsonl scan is a claude-specific resume mechanic (claude's own
	// on-disk session transcripts); non-claude records resume with their
	// stored args/SessionID unchanged. A pinned record skips the scan
	// entirely — see resumeIDFor.
	resumeID := ResumeIDFor(rec)
	isClaude := rec.Harness == "" || rec.Harness == "claude"
	// Re-resolve against current config for the same reason Restart does:
	// waking an agent that has been stopped across an upgrade or a template
	// edit must apply today's wiring, not replay what was frozen at spawn.
	// resolveRestartArgs falls back to the stored args/env whenever it can't
	// re-resolve (ad-hoc agent, deleted template, changed harness).
	resolvedArgs, resolvedEnv, resolvedSecrets, err := resolveRestartArgs(cfg, rec, m.webToken, m.leoMCP, m.env)
	if err != nil {
		return fmt.Errorf("starting %q: %w", name, err)
	}
	args := resolvedArgs
	// A copy's first launch forks its source's conversation; every later
	// one resumes the fork like any other agent.
	forking := rec.ForkFromSession != ""
	switch {
	case forking:
		if args, err = forkArgs(rec, resolvedArgs); err != nil {
			return fmt.Errorf("starting %q: %w", name, err)
		}
	case isClaude:
		args = ResumeArgs(resolvedArgs, resumeID)
	}

	WarnIfSharedRoot(rec.Name, rec.Workspace)
	if err := m.sup.SpawnAgent(SpawnRequest{
		Name:       rec.Name,
		ClaudeArgs: args,
		WorkDir:    rec.Workspace,
		Env:        resolvedEnv,
		EnvSecrets: resolvedSecrets,
		WebPort:    rec.WebPort,
		WebToken:   m.webToken,
		Harness:    rec.Harness,
		Resumed:    true,
	}); err != nil {
		return fmt.Errorf("respawning stopped agent: %w", err)
	}

	rec.Stopped = false
	rec.StoppedReason = ""
	rec.WakeOnMessage = false
	if forking {
		rec.ForkFromSession = ""
	} else {
		rec.SessionID = resumeID
	}
	rec.SessionPinnedAt = nil
	// Persist the re-resolved wiring, same as Restart: leaving the record
	// describing wiring the agent is no longer running would make StaleAgents
	// report it as drifted after every update, forever.
	rec.ClaudeArgs = args
	rec.Env, rec.EnvSecrets = resolvedEnv, resolvedSecrets
	// args was rebuilt fresh with no opening prompt (Start never re-sends
	// one), so the stored brief reference must go with it — otherwise a
	// later Reset would replay a prompt whose $(cat ...) word this record's
	// own ClaudeArgs no longer carries. The file itself is left alone;
	// SweepOpeningPromptBriefs (or a subsequent Delete) cleans it up.
	rec.OpeningBriefID = ""
	if err := agentstore.Save(cfg.HomePath, rec); err != nil {
		log.Printf("agent %q started but agentstore.Save failed: %v — flag may persist until next save", rec.Name, err)
	}

	return nil
}

// Reset forces an agent back to a brand-new conversation: it stops any live
// process/tmux session, clears the persisted SessionID (and marks NoResume so
// a daemon restart racing this call can't resurrect the old session via
// RestoreAgents' jsonl scan), then respawns the agent fresh — the same
// spawn-a-new-session logic Spawn/spawnShared uses, not Resume's --resume
// path. Errors when name has no persisted agentstore record. If the respawn
// itself fails, the record is left in that already-cleared interim state
// (SessionID="", NoResume=true) rather than rolled back;
// re-running Reset on the same name recovers, since the agent is no longer
// live so the stop is skipped and only the spawn is retried.
func (m *Manager) Reset(name string) error {
	cfg, err := m.cfgLoader()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	stored, err := agentstore.Load(agentstore.FilePath(cfg.HomePath))
	if err != nil {
		return fmt.Errorf("loading agentstore: %w", err)
	}
	rec, ok := stored[name]
	if !ok {
		return fmt.Errorf("no agentstore record for %q (cannot reset an unpersisted agent)", name)
	}
	if err := m.checkMovable(rec); err != nil {
		return err
	}
	// Resolve the stored secret references before stopping anything, so a
	// failure leaves the agent running.
	hydrated, err := HydrateEnv(rec, m.env)
	if err != nil {
		return fmt.Errorf("resetting %q: %w", name, err)
	}

	if _, live := m.sup.EphemeralAgents()[name]; live {
		if err := m.checkLaunchable(rec.Harness); err != nil {
			return fmt.Errorf("resetting %q: %w", name, err)
		}
		// Not a dormancy transition — the record below is respawned, not
		// left stopped, so this kill never carries WakeOnMessage.
		if err := m.sup.StopAgent(name, false); err != nil {
			return fmt.Errorf("stopping agent for reset: %w", err)
		}
	}

	rec.SessionID = ""
	rec.NoResume = true
	// A reset discards the conversation, so the switch pin protecting it has
	// nothing left to protect — leaving it set would suppress the transcript
	// scan on some later resume for no reason.
	rec.SessionPinnedAt = nil
	if err := agentstore.Save(cfg.HomePath, rec); err != nil {
		return fmt.Errorf("clearing agent session state: %w", err)
	}

	// Fresh spawn, not resume: strip any stored --session-id/--resume flags,
	// then (claude only) mint and pass a brand-new --session-id the same way
	// spawnShared does for a first spawn. Non-claude harnesses leave
	// storedSessionID empty so the tmux-TUI driver's post-hoc discovery
	// (IDs.Get()=="") re-arms, matching a genuinely fresh spawn.
	isClaude := rec.Harness == "" || rec.Harness == "claude"
	args := ResumeArgs(rec.ClaudeArgs, "")
	storedSessionID := ""
	if isClaude {
		sessionID := session.NewID()
		args = append(args, "--session-id", sessionID)
		storedSessionID = sessionID
	}

	// Reset respawns from the stored record, so permissions would otherwise
	// ride along stale — the same trap resolveRestartArgs avoids. Reset is the
	// heavier hammer (it discards the conversation), so an operator has every
	// reason to expect it to pick up current config. A record whose template
	// is gone has no policy to resolve against; leave its env untouched rather
	// than silently lifting the restriction, matching restart's fallback.
	resetEnv := hydrated
	if tmpl, ok := templateOf(cfg, rec); ok {
		resetEnv = applyPermissions(hydrated, tmpl)
	}

	if err := m.sup.SpawnAgent(SpawnRequest{
		Name:           rec.Name,
		ClaudeArgs:     args,
		WorkDir:        rec.Workspace,
		Env:            resetEnv,
		EnvSecrets:     rec.EnvSecrets,
		WebPort:        rec.WebPort,
		WebToken:       m.webToken,
		Harness:        rec.Harness,
		OpeningBriefID: rec.OpeningBriefID,
	}); err != nil {
		return fmt.Errorf("respawning %q after reset: %w (re-run 'leo agent reset %s' to retry)", name, err, name)
	}

	rec.ClaudeArgs = args
	rec.Env = resetEnv
	rec.SessionID = storedSessionID
	rec.NoResume = false
	if err := agentstore.Save(cfg.HomePath, rec); err != nil {
		log.Printf("agent %q reset but agentstore.Save failed: %v — flag may persist until next save", rec.Name, err)
	}
	return nil
}

// Restart bounces a currently-running agent's tmux session while preserving
// its conversation: it stops the live process, then respawns with --resume
// (the same jsonl-preferring resume logic as Start), leaving Stopped and
// NoResume untouched — unlike Stop/Reset, Restart never marks the record
// dormant and never starts a fresh session. Errors when name has no live
// process (suspended/stopped/unknown agents are not restartable — callers
// driving --all should treat that as a skip, not a failure). If the respawn
// fails after the stop succeeds, the record is left exactly as before (still
// pointing at the same SessionID/ClaudeArgs) so the agent is not left flagged
// as suspended; re-running Restart retries the respawn since the agent is no
// longer live.
//
// Restart is also the one deliberate "apply current config" verb: for an
// agent spawned from a template that still exists in the current config,
// with its effective harness unchanged, it rebuilds ClaudeArgs/Env from
// today's defaults+template cascade (see resolveRestartArgs) before
// resuming — so a harness_options/model change made after the agent started
// takes effect on restart. Ad-hoc agents (no Template), agents whose
// template was deleted, and agents whose effective harness changed all fall
// back to the stored args/env unchanged, since re-resolving those safely
// isn't possible.
func (m *Manager) Restart(name string) error {
	_, live := m.sup.EphemeralAgents()[name]
	cfg, err := m.cfgLoader()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	stored, err := agentstore.Load(agentstore.FilePath(cfg.HomePath))
	if err != nil {
		return fmt.Errorf("loading agentstore: %w", err)
	}
	rec, ok := stored[name]
	if !ok {
		if !live {
			return fmt.Errorf("agent %q is not running", name)
		}
		return fmt.Errorf("no agentstore record for %q (cannot restart an unpersisted agent)", name)
	}
	if err := m.checkMovable(rec); err != nil {
		return err
	}

	// A not-live record is only restartable when it was stopped BY THE
	// SYSTEM after a failed boot-time restore (RestoreAgents sets Stopped
	// plus a StoppedReason — see internal/service/agents.go) — this is the
	// recovery path for that record, spawning it fresh instead of erroring
	// "stopped" like a genuinely dormant agent. A user- or sweep-stopped
	// record (Stopped with no reason) or one Resolve simply couldn't find
	// still hits the errors below; Resolve deliberately excludes every
	// stopped record, live or not, so this check re-derives "recoverable"
	// straight from the stored fields rather than trusting the caller's
	// resolution.
	recoverable := rec.IsFailedRestore()
	if !live && !recoverable {
		if rec.Stopped {
			return fmt.Errorf("%w: %q; start it first", ErrAgentStopped, name)
		}
		return fmt.Errorf("agent %q is not running", name)
	}

	// Resolve BEFORE stopping: a named environment config no longer defines
	// must fail the restart with the agent still running, not strand it.
	args, env, secrets, err := resolveRestartArgs(cfg, rec, m.webToken, m.leoMCP, m.env)
	if err != nil {
		return fmt.Errorf("restarting %q: %w", name, err)
	}

	if live {
		if err := m.checkLaunchable(rec.Harness); err != nil {
			return fmt.Errorf("restarting %q: %w", name, err)
		}
		// Not a dormancy transition — the agent is respawned immediately
		// below, so this kill never carries WakeOnMessage.
		if err := m.sup.StopAgent(name, false); err != nil {
			return fmt.Errorf("stopping agent for restart: %w", err)
		}
	}

	// Claude-specific resume mechanic, matching Resume: prefer the newest
	// on-disk jsonl transcript over the stored SessionID so a /clear session
	// the store never saw is still picked up, unless the record is pinned to
	// a template's own session — see resumeIDFor.
	resumeID := ResumeIDFor(rec)
	isClaude := rec.Harness == "" || rec.Harness == "claude"

	if isClaude {
		args = ResumeArgs(args, resumeID)
	}

	if err := m.sup.SpawnAgent(SpawnRequest{
		Name:       rec.Name,
		ClaudeArgs: args,
		WorkDir:    rec.Workspace,
		Env:        env,
		EnvSecrets: secrets,
		WebPort:    rec.WebPort,
		WebToken:   m.webToken,
		Harness:    rec.Harness,
	}); err != nil {
		return fmt.Errorf("respawning %q after restart: %w (re-run 'leo agent restart %s' to retry)", name, err, name)
	}

	rec.ClaudeArgs = args
	rec.Env, rec.EnvSecrets = env, secrets
	rec.SessionID = resumeID
	rec.SessionPinnedAt = nil
	// See the identical OpeningBriefID comment in Start: args was rebuilt
	// fresh with no opening prompt, so the stored brief reference must go
	// with it.
	rec.OpeningBriefID = ""
	// Clear a failed-restore's system-stopped markers now that the recovery
	// spawn above succeeded. A no-op for the ordinary live-restart path,
	// where both fields are already zero.
	rec.Stopped = false
	rec.StoppedReason = ""
	if err := agentstore.Save(cfg.HomePath, rec); err != nil {
		log.Printf("agent %q restarted but agentstore.Save failed: %v — stored SessionID may lag until next save", name, err)
	}
	return nil
}

// resolveRestartArgs decides whether Restart can safely re-resolve rec's
// ClaudeArgs/Env from cfg's current template+defaults cascade, or must fall
// back to what's already stored. It returns args WITHOUT any --resume/
// --session-id mutation — Restart applies that afterward, same as a fresh
// resolveRestartArgs-less restart did.
//
// Re-resolution requires all of:
//   - rec.Template is set (ad-hoc/from-agent spawns have no template to
//     re-resolve against)
//   - that template still exists in cfg (a deleted template can't be
//     re-resolved; keep the agent on its last-known-good args)
//   - the effective harness is unchanged (swapping harness under a resumed
//     conversation is not supported — the resume mechanic, MCP bridge, and
//     env shape all differ per harness)
//
// When it re-resolves, env is rebuilt layer by layer exactly like a fresh
// spawn (see spawnShared/spawnWorktreeCore): the harness env and template env
// as the base, then rec.InheritedEnv re-pruned against the CURRENT harness
// env (not the stale spawn-time pruning — a harness env key that didn't
// exist yet at spawn time must still be able to win here), then rec.SpawnEnv
// (the caller's explicit --env overrides) always winning on top. Legacy
// records (both SpawnEnv and InheritedEnv nil, Env non-nil — written before
// either field existed) still get re-resolved args, and keep every stored env
// key except those the current harness env owns: leo has no record of which
// layer produced which key, so it layers the stored env over a freshly
// computed harness env rather than reconstructing it — caller-supplied env is
// never dropped, while harness-owned keys stay current.
//
// LEO_PERMISSIONS is the one exception to "caller-supplied env is never
// dropped": leo derives it from the template on every launch and normalizes
// it after the merge (see applyPermissions), so a restriction removed from
// config cannot survive in a stored layer.
//
// The one hard failure is a named environment the record (or its template)
// references that config no longer defines: replaying the stored env would
// silently run the agent on the wrong account, so the error is returned and
// the caller must not bounce the agent.
func resolveRestartArgs(cfg *config.Config, rec agentstore.Record, webToken string, mcp leomcp.Server, x config.Expander) (args []string, env map[string]string, secrets map[string]secretenv.Ref, err error) {
	// The stored launch is replayed as is, except its leo MCP server, which
	// moves to mcp's binary (a record may predate that, or name another leo),
	// and its secret references, which re-resolve (agents.json never holds
	// their values).
	returnFallback := func() ([]string, map[string]string, map[string]secretenv.Ref, error) {
		hydrated, err := HydrateEnv(rec, x)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("agent %q: %w", rec.Name, err)
		}
		args, env, err := mcp.MigrateLaunch(cfg, rec.Harness, rec.ClaudeArgs, hydrated)
		if err != nil {
			log.Printf("[agent:%s] migrating its leo MCP server: %v", rec.Name, err)
		}
		return args, env, rec.EnvSecrets, nil
	}

	if rec.Template == "" {
		return returnFallback()
	}
	tmpl, ok := templateOf(cfg, rec)
	if !ok {
		return returnFallback()
	}
	if normalizeHarness(cfg.TemplateHarness(tmpl)) != normalizeHarness(rec.Harness) {
		return returnFallback()
	}

	newArgs, newEnv, newSecrets, err := resolveTemplateWiring(cfg, rec, tmpl, webToken, mcp, keepUnattributedEnv, x)
	if errors.Is(err, errWiringNotBuilt) {
		// BuildTemplateArgs already logged the failure; keep the agent alive
		// on its last-known-good args rather than respawning it broken.
		return returnFallback()
	}
	if err != nil {
		return nil, nil, nil, err
	}
	return newArgs, newEnv, newSecrets, nil
}

// envPolicy decides what resolveTemplateWiring does with a record whose stored
// env cannot be split back into layers — the shape of every agent spawned
// before SpawnEnv/InheritedEnv existed, and of every ordinary spawn made with
// no --env overrides.
type envPolicy int

const (
	// keepUnattributedEnv layers the stored env over a freshly computed
	// harness env, so caller-supplied keys survive a restart or resume. Safe
	// there because the template is not changing: the stored env came from
	// this same template.
	keepUnattributedEnv envPolicy = iota
	// rebuildEnvFromTemplate discards the stored env and rebuilds from the
	// template being resolved. Required when the TEMPLATE changes: keeping it
	// would carry the departing template's env — proxy endpoints, auth tokens,
	// per-template flags — onto a template that never asked for it, while the
	// arriving template's own env never arrived at all. Caller-supplied
	// SpawnEnv and inherited env still layer on top; only the unattributable
	// blob is dropped.
	rebuildEnvFromTemplate
)

// errWiringNotBuilt is returned by resolveTemplateWiring when the harness
// refused to build args (already logged), which each caller answers
// differently: restart/resume keep the agent on its last-known-good wiring,
// while SwitchTemplate fails the switch outright, since falling back there
// would respawn the agent on the DEPARTING template's args while the record
// claims the new one.
var errWiringNotBuilt = errors.New("building launch wiring failed")

// resolveTemplateWiring rebuilds rec's launch args and env from tmpl as a fresh
// spawn would, minus any session-selection flag — callers apply --resume or a
// minted --session-id themselves. It returns errWiringNotBuilt when the harness
// refused to build args, and a *config.UnknownEnvironmentError when the
// record's (or template's) named environments no longer resolve.
//
// policy decides the fate of stored env keys leo cannot attribute to a layer;
// see envPolicy.
//
// Env is layered exactly like a fresh spawn (see spawnShared/spawnWorktreeCore):
// harness env and template env as the base, then rec.InheritedEnv re-pruned
// against the CURRENT harness env (not the stale spawn-time pruning — a harness
// env key that didn't exist yet at spawn time must still be able to win here),
// then rec.SpawnEnv (the caller's explicit --env overrides) always winning on
// top, with applyPermissions normalizing LEO_PERMISSIONS from tmpl.
func resolveTemplateWiring(cfg *config.Config, rec agentstore.Record, tmpl config.TemplateConfig, webToken string, mcp leomcp.Server, policy envPolicy, x config.Expander) ([]string, map[string]string, map[string]secretenv.Ref, error) {
	// Named environments first: a name config no longer defines fails the
	// whole resolve before any harness work or side effect.
	named, err := cfg.NamedLayer(cfg.EnvironmentNames(rec.Environments, tmpl.Environments), x)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("agent %q: %w", rec.Name, err)
	}
	literal, err := x.LiteralLayer(templateEnvScope(rec.Template), tmpl.Env)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("agent %q: template %q: %w", rec.Name, rec.Template, err)
	}
	// Empty prompt: these paths rejoin or restart an existing agent, they
	// never re-send an opening prompt.
	layers := envLayers{named: named, literal: literal, inherited: storedInherited(rec), spawn: rec.SpawnEnv}
	newArgs, newHarnessEnv := BuildTemplateArgs(cfg, tmpl, rec.Name, rec.Workspace, "", webToken, mcp, launchEnvOf(layers))
	if newArgs == nil {
		return nil, nil, nil, errWiringNotBuilt
	}

	var (
		newEnv  map[string]string
		secrets map[string]secretenv.Ref
	)
	if policy == rebuildEnvFromTemplate || rec.EnvLayered || rec.SpawnEnv != nil || rec.InheritedEnv != nil || rec.InheritedSecrets != nil || rec.Env == nil {
		layers.harness = newHarnessEnv
		newEnv, secrets, err = composeEnv(layers, tmpl, x)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("agent %q: %w", rec.Name, err)
		}
	} else {
		// Legacy record: leo can't tell which layer produced which stored key,
		// so it layers rather than reconstructs. Every stored key survives
		// except the ones the CURRENT harness env owns — those are stale by
		// definition (they were computed at spawn time, possibly by an older
		// leo), so today's value wins, exactly as it does for InheritedEnv
		// above. Keeping the stored env wholesale instead would freeze the
		// harness env forever: a var introduced by an upgrade could never
		// reach the agent, making restart a silent no-op for env-delivered
		// fixes and leaving reset — which discards the conversation — as the
		// only way in.
		// Named environments and the template's literal env come from current
		// config (expanded), so they are current by definition and shadow the
		// stale stored keys too — a stored raw "~/x" must not outlive the
		// expansion. Only unattributed keys survive from the stored env.
		ownedLayer := config.MergeLayers(config.ValuesLayer(newHarnessEnv), named, literal)
		owned, err := x.ResolveLayer(ownedLayer)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("agent %q: %w", rec.Name, err)
		}
		newEnv = applyPermissions(mergeEnv(owned, pruneEnv(withoutLaunchMode(rec.Env), owned)), tmpl)
		secrets = refsOf(ownedLayer)
	}

	return newArgs, newEnv, secrets, nil
}

// RestartResult summarizes the outcome of a RestartAll batch: which agents
// were actually bounced, which were skipped because they weren't running
// (suspended/stopped agents are not restartable), and any per-agent errors
// encountered along the way. A batch failure on one agent never aborts the
// rest — every running agent gets its own attempt.
type RestartResult struct {
	Restarted []string
	Skipped   []string
	Failed    map[string]error
}

// RestartAll bounces every live agent (see Restart), plus every recoverable
// failed-restore record (Status=="stopped" with a non-empty StoppedReason —
// see markFailedRestore), skipping only the genuinely intentionally-down
// ones: stopped records the user (or the idle sweep) stopped themselves
// (Status=="stopped" with an empty StoppedReason). Everything else the
// supervisor still holds live — including "starting" and "restarting"
// (crash-loop backoff) agents — is bounced; restarting a backing-off agent
// simply short-circuits its crash loop with a fresh spawn.
//
// Including recoverable stopped records here matters at fleet scale: without
// it, a NAS mount that comes back late strands every affected shared agent in
// Stopped state with no batch recovery path — an operator would need to run
// `leo agent restart <name>` once per agent instead of a single "restart all"
// click in the web UI. Restart itself already knows how to recover such a
// record (see its recoverable-record handling); RestartAll only had to stop
// skipping it.
//
// Failures are isolated per-agent so one bad respawn doesn't block the rest of
// the batch.
func (m *Manager) RestartAll() RestartResult {
	result := RestartResult{Failed: map[string]error{}}
	for _, rec := range m.List() {
		// A "restoring" record is awaiting the daemon's own restore and has
		// no process to bounce yet; skip it like an unrestored stopped one.
		if rec.Status == "restoring" || (rec.Status == "stopped" && rec.StoppedReason == "") {
			result.Skipped = append(result.Skipped, rec.Name)
			continue
		}
		if err := m.Restart(rec.Name); err != nil {
			result.Failed[rec.Name] = err
			continue
		}
		result.Restarted = append(result.Restarted, rec.Name)
	}
	return result
}

// Delete removes the agentstore record for name — the only thing that ever
// removes a record — plus its on-disk worktree and branch when it has one.
// Unlike the old Prune, Delete accepts a shared-workspace agent (nothing on
// disk to remove beyond the record itself); it still refuses a live agent
// with ErrAgentStillRunning, since deletion is a two-step act on anything
// currently doing work — stop it first. ErrWorktreeDirty / ErrBranchNotMerged
// surface from the git layer when --force is required to proceed.
//
// DeletePlan describes what Delete would remove for a resolved name, without
// removing anything. It is the single source of truth for the "does this
// agent have a worktree" test so the CLI, picker, and web UI can each render
// an accurate confirmation without duplicating Delete's own isWorktree check.
type DeletePlan struct {
	// Name is the canonical agent name (query resolved).
	Name string `json:"name"`
	// HasWorktree mirrors Delete's isWorktree test: true when the agent has a
	// dedicated git worktree (Branch and CanonicalPath both set).
	HasWorktree bool `json:"has_worktree"`
	// Branch is the worktree's branch name; empty for a shared-workspace agent.
	Branch string `json:"branch,omitempty"`
	// WorktreePath is the agent's own workspace directory (the worktree
	// checkout Delete would remove); empty for a shared-workspace agent.
	WorktreePath string `json:"worktree_path,omitempty"`
}

// DeletePlan resolves name (shorthand or canonical, live or dormant) and
// reports what Manager.Delete would remove — it performs no mutation. Callers
// use it to render a confirmation before calling Delete for real.
func (m *Manager) DeletePlan(name string) (DeletePlan, error) {
	resolved, err := m.Resolve(name)
	if err != nil {
		return DeletePlan{}, err
	}

	cfg, err := m.cfgLoader()
	if err != nil {
		return DeletePlan{}, fmt.Errorf("loading config: %w", err)
	}
	stored, err := agentstore.Load(agentstore.FilePath(cfg.HomePath))
	if err != nil {
		return DeletePlan{}, fmt.Errorf("loading agentstore: %w", err)
	}
	rec, ok := stored[resolved.Name]
	if !ok {
		return DeletePlan{}, fmt.Errorf("no agentstore record for %q", resolved.Name)
	}

	isWorktree := rec.Branch != "" && rec.CanonicalPath != ""
	plan := DeletePlan{Name: rec.Name, HasWorktree: isWorktree}
	if isWorktree {
		plan.Branch = rec.Branch
		plan.WorktreePath = rec.Workspace
	}
	return plan, nil
}

// ConfirmText renders the single line of "what will be removed" text shared
// by the CLI's delete prompt and the picker's confirm dialog, e.g.:
//
//	removes worktree + branch feat/foo
//	removes the worktree (branch feat/foo kept)
//	removes the agent record only
//
// deleteBranch mirrors the DeleteOptions.DeleteBranch the caller intends to
// pass to Delete, so the text always matches what will actually happen.
func (p DeletePlan) ConfirmText(deleteBranch bool) string {
	if !p.HasWorktree {
		return "removes the agent record only"
	}
	if deleteBranch {
		return fmt.Sprintf("removes worktree + branch %s", p.Branch)
	}
	return fmt.Sprintf("removes the worktree (branch %s kept)", p.Branch)
}

func (m *Manager) Delete(ctx context.Context, name string, opts DeleteOptions) error {
	// Resolve first so shorthand/fuzzy queries reach a dormant record — see
	// Start's identical rationale.
	resolved, err := m.Resolve(name)
	if err != nil {
		return err
	}
	name = resolved.Name

	cfg, err := m.cfgLoader()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}

	stored, err := agentstore.Load(agentstore.FilePath(cfg.HomePath))
	if err != nil {
		return fmt.Errorf("loading agentstore: %w", err)
	}
	rec, ok := stored[name]
	if !ok {
		return fmt.Errorf("no agentstore record for %q", name)
	}

	if live := m.sup.EphemeralAgents(); live != nil {
		if _, alive := live[name]; alive {
			return ErrAgentStillRunning
		}
	}

	isWorktree := rec.Branch != "" && rec.CanonicalPath != ""
	if isWorktree {
		if err := git.RemoveWorktree(ctx, rec.CanonicalPath, rec.Workspace, opts.Force); err != nil {
			return err
		}
		if opts.DeleteBranch {
			if err := git.DeleteBranch(ctx, rec.CanonicalPath, rec.Branch, opts.Force); err != nil {
				return err
			}
		}
	}

	agentstore.Remove(cfg.HomePath, name)
	if m.nameObserver != nil {
		m.nameObserver.AgentRemoved(name)
	}
	// What it never took is dropped, and its senders told.
	if mail, ok := m.sup.(mailKeeper); ok {
		mail.DropAgentMail(name)
	}
	m.attention.Remove(name)
	// Failed tasks outlive a stop; deletion is where they finally go.
	m.progress.RemoveAgent(name)
	removeSettingsSpill(cfg.HomePath, name)
	// The agent is gone for good now, so the opening-prompt brief (if any) is
	// removed here — the one path that actually deletes it (see Stop's
	// contract, which deliberately leaves it for a later Reset to reuse).
	removeOpeningPromptBrief(cfg.HomePath, rec.OpeningBriefID)
	// Delete only ever reaches here for a not-live agent (the EphemeralAgents
	// check above already rejected a live one), verbatim the rationale
	// announceStoppedIfNotLive documents for Stop: nothing else along this
	// path calls sup.StopAgent, so nothing else would announce the removal.
	m.publish(observe.Event{
		Type:    observe.EventAgentStopped,
		Payload: &observe.AgentStoppedPayload{Agent: name},
	})
	m.notifyGone(name)
	return nil
}

// SessionName returns the tmux session name for an agent. Idempotent: if
// `name` is already a fully-qualified agent name (i.e. begins with "leo-"),
// it is returned unchanged so callers can pass either an agent.Record.Name
// or a bare identifier without producing "leo-leo-…" double prefixes.
func SessionName(name string) string {
	if strings.HasPrefix(name, "leo-") {
		return name
	}
	return "leo-" + name
}

// SessionName returns the tmux session name for an agent.
func (m *Manager) SessionName(name string) string {
	return SessionName(name)
}

// handleForRecord builds the harness.SessionHandle a SessionDriver needs to
// act on an agentstore record — shared by ResolveHandle (web message
// dispatch) and Logs (non-tmux history tail). Env is the stored env, without
// the record's secret-derived keys: drivers read only config-dir keys
// (CLAUDE_CONFIG_DIR, CODEX_HOME) from it, and it is never a launch env.
func (m *Manager) handleForRecord(homePath string, rec agentstore.Record) harness.SessionHandle {
	return harness.SessionHandle{
		Kind:        harness.KindAgent,
		Name:        rec.Name,
		TmuxSession: m.SessionName(rec.Name),
		Workspace:   rec.Workspace,
		HomePath:    homePath,
		Env:         rec.Env,
		TmuxPath:    m.tmuxPath,
		IDs:         NewAgentIDs(homePath, rec.Name),
	}
}

// ResolveHandle resolves an agent name to its harness name and the
// harness.SessionHandle a SessionDriver needs to deliver a message to it.
// Implements the web package's agent-side handle resolver seam (mirrors the
// process-side resolver wired at service boot): ok=false means "not an
// ephemeral agent" (unknown name, no agentstore record yet, or a Stopped
// record — see below), in which case the caller falls back to today's tmux
// behavior.
//
// A Stopped record (live-user-stopped, or a failed-restore record RestoreAgents
// kept around — see markFailedRestore) has no tmux session to deliver into.
// The claude message path never hits this problem: it validates the target
// against live process states (handleWebAgentMessage's `states` check), which
// a Stopped record never appears in, so it falls through to a clean "no such
// agent" 404 instead. A non-claude (codex/opencode) target skips that check
// entirely and dispatches straight off ResolveHandle's ok=true, so without
// this guard a Stopped non-claude record would inject into a dead tmux
// session instead of getting the same clean not-found.
func (m *Manager) ResolveHandle(name string) (string, harness.SessionHandle, bool) {
	cfg, err := m.cfgLoader()
	if err != nil {
		return "", harness.SessionHandle{}, false
	}
	records, err := agentstore.Load(agentstore.FilePath(cfg.HomePath))
	if err != nil {
		return "", harness.SessionHandle{}, false
	}
	rec, ok := records[name]
	if !ok || rec.Stopped {
		return "", harness.SessionHandle{}, false
	}
	harnessName := rec.Harness
	if harnessName == "" {
		harnessName = "claude"
	}
	return harnessName, m.handleForRecord(cfg.HomePath, rec), true
}

// Logs returns the last `lines` lines of output from the agent's tmux pane.
// Every harness (claude, codex, opencode) drives its TUI inside a resident
// tmux pane, so capture-pane is the single source of truth here. If lines <=
// 0, returns the whole scrollback.
func (m *Manager) Logs(name string, lines int) (string, error) {
	live := m.sup.EphemeralAgents()
	if _, ok := live[name]; !ok {
		if m.Stopped(name) {
			return "", fmt.Errorf("%w: %q; start it first", ErrAgentStopped, name)
		}
		return "", fmt.Errorf("agent %q not running", name)
	}

	tmuxPath := m.tmuxPath
	if tmuxPath == "" {
		found, err := tmux.Locate()
		if err != nil {
			return "", fmt.Errorf("locating tmux: %w", err)
		}
		tmuxPath = found
	}

	session := m.SessionName(name)
	// Best-effort: fall back to the active-pane target if the concrete pane
	// can't be resolved, rather than erroring louder than before ResolvePane
	// existed.
	target := tmux.ResolvePaneOrFallback(context.Background(), tmuxPath, session)
	subArgs := []string{"capture-pane", "-t", target, "-p"}
	if lines > 0 {
		subArgs = append(subArgs, "-S", fmt.Sprintf("-%d", lines))
	} else {
		subArgs = append(subArgs, "-S", "-")
	}

	out, err := exec.Command(tmuxPath, tmux.Args(subArgs...)...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("tmux capture-pane: %s", string(out))
	}
	return string(out), nil
}

// Rename changes an agent's identity. The agent is fuzzy-resolved from query,
// the new name is normalized and checked for collisions, the live supervisor
// state is renamed in place (zero restart) when the agent is running, and the
// persisted record is re-keyed with its --name flag rewritten. Stopped worktree
// agents skip the supervisor and only re-key the store.
func (m *Manager) Rename(query, rawNewName string) (Record, error) {
	rec, err := m.Resolve(query)
	if err != nil {
		// Resolve matches live and suspended agents but never a stopped one.
		// A stopped worktree agent is kept in the store with Stopped=true, so
		// fall back to an exact agentstore lookup (raw and normalized) before
		// surfacing the resolve error.
		fallback, ok := m.resolveStored(query)
		if !ok {
			return Record{}, err
		}
		rec = fallback
	}
	oldName := rec.Name

	newName, err := renameTargetName(rawNewName)
	if err != nil {
		return Record{}, err
	}
	if newName == oldName {
		return Record{}, fmt.Errorf("%w: %q", ErrAgentNameUnchanged, oldName)
	}

	cfg, err := m.cfgLoader()
	if err != nil {
		return Record{}, fmt.Errorf("loading config: %w", err)
	}

	// Pre-check the store for a newName collision BEFORE touching the live
	// supervisor. RenameAgent only checks live state/reservations, so without
	// this a live agent could be renamed into a STOPPED record's name —
	// tmux/maps would re-key but agentstore.Rename would then error on the
	// collision, leaving supervisor and store inconsistent. A missing store
	// file (no agents persisted yet) yields a non-nil empty map alongside an
	// ErrNotExist, so it correctly reports "no collision"; any other load
	// error is surfaced.
	records, err := agentstore.Load(agentstore.FilePath(cfg.HomePath))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Record{}, fmt.Errorf("loading agent records: %w", err)
	}
	if err := m.checkMovable(records[oldName]); err != nil {
		return Record{}, err
	}
	if _, exists := records[newName]; exists {
		return Record{}, fmt.Errorf("%w: %q", ErrAgentNameTaken, newName)
	}
	// Names may omit the leo- prefix, but tmux sessions never do, so "foo"
	// and "leo-foo" would share one session. Reject any other stored record
	// or live agent whose session name matches the new one.
	if clash, ok := sessionClash(oldName, newName, records, m.sup.EphemeralAgents()); ok {
		return Record{}, fmt.Errorf("%w: %q (tmux session %s is used by %q)", ErrAgentNameTaken, newName, SessionName(newName), clash)
	}

	persistRename := func() error {
		return agentstore.Rename(cfg.HomePath, oldName, newName, func(r agentstore.Record) agentstore.Record {
			r.Name = newName
			r.ClaudeArgs = rewriteNameArg(r.ClaudeArgs, newName)
			return r
		})
	}

	if _, live := m.sup.EphemeralAgents()[oldName]; live {
		if err := m.sup.RenameAgent(oldName, newName); err != nil {
			return Record{}, fmt.Errorf("renaming running agent: %w", err)
		}
		if err := persistRename(); err != nil {
			return Record{}, fmt.Errorf("persisting rename: %w", err)
		}
		m.attention.Move(oldName, newName)
		m.progress.Move(oldName, newName)
		// The supervisor announced the new name before the record moved, so
		// its view carries no appearance; the record (manual values
		// included) is filed under newName now.
		m.publishAppearance(cfg, newName, rec.Template, rec.Environments, rec.ManualAppearance)
	} else {
		// Not live: sup.RenameAgent (and its announce) never runs, so this
		// path announces on its own — but only AFTER persistRename succeeds.
		// Announcing first would tell every stream consumer the rename
		// happened even if the store write then failed, leaving the agent
		// under its old name with no compensating event to undo the
		// announce. See the finding this closes.
		//
		// Its undelivered messages move first: a rename they could not
		// follow would part the agent from them (or hand them to whoever
		// takes the old name next).
		mail, keepsMail := m.sup.(mailKeeper)
		if keepsMail {
			if err := mail.RenameAgentMail(oldName, newName); err != nil {
				return Record{}, fmt.Errorf("moving undelivered messages: %w", err)
			}
		}
		if err := persistRename(); err != nil {
			if keepsMail {
				if undoErr := mail.RenameAgentMail(newName, oldName); undoErr != nil {
					return Record{}, fmt.Errorf("persisting rename: %w (and its undelivered messages stayed under %s: %v)", err, newName, undoErr)
				}
			}
			return Record{}, fmt.Errorf("persisting rename: %w", err)
		}
		m.announceRename(cfg, rec, oldName, newName)
		// Not live, so nothing runs with --settings <oldName>.json; the next
		// launch writes <newName>.json, and the old file may hold
		// credentials. A live agent keeps its file until the startup
		// SweepSettingsSpills, since its claude may re-read it.
		removeSettingsSpill(cfg.HomePath, oldName)
		// Unlike the settings spill, the opening-prompt brief file (if any) is
		// deliberately left in place under its original path: persistRename
		// keeps r.OpeningBriefID unchanged (only rewriteNameArg touches
		// ClaudeArgs, and that's just the --name flag value), so a later
		// Reset under the new name can still replay the original prompt. See
		// removeOpeningPromptBrief's doc comment for the one path that does
		// remove it (Delete).
		// After the announce, so consumers see the new name spawn before
		// its carried attention arrives.
		m.attention.Move(oldName, newName)
		// Stopped agents keep failed tasks; they follow the rename too.
		m.progress.Move(oldName, newName)
	}

	if m.nameObserver != nil {
		m.nameObserver.AgentRenamed(oldName, newName)
	}
	rec.Name = newName
	return rec, nil
}

// announceRename publishes the same agent_stopped-then-agent_spawned
// sequence service.Supervisor.RenameAgent publishes for a live rename,
// for the not-live path where that call never happens. Unlike the live
// path (which zeroes Template/Repo/Branch/Model because the agentstore
// record isn't re-keyed yet when it publishes), rec here already carries
// them from the stored record, so the spawned view is fully populated.
func (m *Manager) announceRename(cfg *config.Config, rec Record, oldName, newName string) {
	m.publish(observe.Event{
		Type:    observe.EventAgentStopped,
		Payload: &observe.AgentStoppedPayload{Agent: oldName},
	})

	agent := observe.Agent{
		Name:      newName,
		Template:  rec.Template,
		Repo:      rec.Repo,
		Workspace: rec.Workspace,
		Branch:    rec.Branch,
		SpawnedAt: rec.SpawnedAt,
	}
	agent.Status, agent.WakeOnMessage = observe.AgentDormancy("stopped", rec.WakeOnMessage)
	agent.Environments, agent.EnvironmentsSource, agent.EnvironmentError = EnvironmentsView(cfg, newName, rec.Template, rec.Environments)
	agent.Appearance = AgentAppearance(cfg, newName, rec.Template, rec.Environments, rec.ManualAppearance)
	if cfg != nil && cfg.Brief.Enabled {
		agent.Brief = rec.Brief.Clone()
	}
	if cfg != nil && rec.Template != "" {
		if tmpl, ok := cfg.Templates[rec.Template]; ok {
			agent.Model = cfg.TemplateModel(tmpl)
			agent.Harness = cfg.TemplateHarness(tmpl)
		}
	}
	m.publish(observe.Event{
		Type:    observe.EventAgentSpawned,
		Payload: &observe.AgentSpawnedPayload{Agent: agent},
	})
}

// resolveStored finds a persisted (possibly stopped) agent by exact name when
// the live resolver cannot. It tries the raw query first, then the normalized
// form, so both "leo-foo" and "foo" locate the same record. Returns false when
// the store is unreadable or no exact match exists.
func (m *Manager) resolveStored(query string) (Record, bool) {
	stored, ok := m.loadStoreForFallback()
	if !ok {
		return Record{}, false
	}
	for _, name := range exactNameCandidates(query) {
		if _, ok := stored[name]; ok {
			r := Record{Name: name}
			mergeStored(&r, stored)
			return r, true
		}
	}
	return Record{}, false
}

// loadStoreForFallback loads the agentstore for an exact-name fallback
// lookup (resolveStored). A missing store file means nothing is persisted
// yet — treat as no match, not a hard failure. A real load error (parse,
// permission) is also treated as "not found" here so callers surface their
// original resolve error rather than an opaque store error; loadLocked
// returns a non-nil empty map on error so the lookup simply finds nothing.
func (m *Manager) loadStoreForFallback() (map[string]agentstore.Record, bool) {
	cfg, err := m.cfgLoader()
	if err != nil {
		return nil, false
	}
	stored, err := agentstore.Load(agentstore.FilePath(cfg.HomePath))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, false
	}
	return stored, true
}

// exactNameCandidates returns the raw query and its normalized form (when
// valid) as exact-match candidates for a store lookup — used by
// resolveStored so both "leo-foo" and "foo" locate the same record.
func exactNameCandidates(query string) []string {
	candidates := []string{strings.TrimSpace(query)}
	if norm, err := NormalizeAgentName(query); err == nil {
		candidates = append(candidates, norm)
	}
	return candidates
}

// rewriteNameArg returns a copy of args with the value following --name replaced
// by newName. If --name is absent the args are returned unchanged.
func rewriteNameArg(args []string, newName string) []string {
	out := make([]string, len(args))
	copy(out, args)
	for i := 0; i+1 < len(out); i++ {
		if out[i] == "--name" {
			out[i+1] = newName
			break
		}
	}
	return out
}

// ErrConfigUnavailable is the only thing a failed config load says to a
// Manager caller. The loader's own error can quote the rejected file's contents
// (a YAML type error echoes the offending value), and Manager errors reach API
// clients, so the detail is logged here and goes no further.
var ErrConfigUnavailable = errors.New("config unavailable")

func sanitizeConfigErrors(load ConfigLoader) ConfigLoader {
	if load == nil {
		return nil
	}
	return func() (*config.Config, error) {
		cfg, err := load()
		if err != nil {
			log.Printf("agent manager: loading config: %v", err)
			return nil, ErrConfigUnavailable
		}
		return cfg, nil
	}
}

// lookupTemplate resolves a spawn's template: an unknown name is an
// *UnknownTemplateError, an invalid lead template its
// *config.InvalidEntryError.
func lookupTemplate(cfg *config.Config, name string) (config.TemplateConfig, error) {
	tmpl, err := cfg.LookupTemplate(name)
	var unknown *config.UnknownEntryError
	if errors.As(err, &unknown) {
		return config.TemplateConfig{}, &UnknownTemplateError{Name: name}
	}
	return tmpl, err
}

// UnknownTemplateError reports a spawn that names no template, or one config
// does not define. The caller's mistake: API layers map it to 400.
type UnknownTemplateError struct{ Name string }

func (e *UnknownTemplateError) Error() string {
	if e.Name == "" {
		return "template is required"
	}
	return fmt.Sprintf("template %q not found", e.Name)
}

// sessionClash reports another agent (stored or live, never oldName itself)
// whose tmux session name equals the one newName would get.
func sessionClash(oldName, newName string, records map[string]agentstore.Record, live map[string]ProcessState) (string, bool) {
	want := SessionName(newName)
	for name := range records {
		if name != oldName && SessionName(name) == want {
			return name, true
		}
	}
	for name := range live {
		if name != oldName && SessionName(name) == want {
			return name, true
		}
	}
	return "", false
}
