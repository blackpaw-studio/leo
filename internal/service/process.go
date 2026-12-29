package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/blackpaw-studio/leo/internal/agent"
	"github.com/blackpaw-studio/leo/internal/agentmove"
	"github.com/blackpaw-studio/leo/internal/agentstore"
	"github.com/blackpaw-studio/leo/internal/chat"
	"github.com/blackpaw-studio/leo/internal/clienttools"
	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/daemon"
	"github.com/blackpaw-studio/leo/internal/env"
	"github.com/blackpaw-studio/leo/internal/follow"
	"github.com/blackpaw-studio/leo/internal/harness"
	claudeharness "github.com/blackpaw-studio/leo/internal/harness/claude"
	"github.com/blackpaw-studio/leo/internal/leomcp"
	"github.com/blackpaw-studio/leo/internal/leotools"
	"github.com/blackpaw-studio/leo/internal/machine"
	"github.com/blackpaw-studio/leo/internal/managed"
	"github.com/blackpaw-studio/leo/internal/observe"
	"github.com/blackpaw-studio/leo/internal/presence"
	"github.com/blackpaw-studio/leo/internal/secretenv"
	"github.com/blackpaw-studio/leo/internal/sidebarlayout"
	"github.com/blackpaw-studio/leo/internal/startup"
	"github.com/blackpaw-studio/leo/internal/tmux"
)

// Testability seams
var (
	startProcess     = defaultStartProcess
	findProcess      = os.FindProcess
	readFile         = os.ReadFile
	writeFile        = os.WriteFile
	removeFile       = os.Remove
	renameFile       = os.Rename
	mkdirAll         = os.MkdirAll
	createTempFile   = os.CreateTemp
	openLogFile      = defaultOpenLogFile
	supervisedExecFn = defaultSupervisedExec
	setenvFn         = os.Setenv
	resolveTmuxFn    = tmux.Resolve
)

func resolveViewerMenuBinding(executable func() (string, error), configPath string) (tmux.ViewerMenuBinding, error) {
	leoPath, err := executable()
	if err != nil {
		return tmux.ViewerMenuBinding{}, fmt.Errorf("resolve leo executable for tmux viewer menu: %w", err)
	}
	return tmux.ViewerMenuBinding{LeoPath: leoPath, ConfigPath: configPath}, nil
}

func resolveViewerMenuBindings(executable func() (string, error), configPath string, warnings io.Writer) []tmux.ViewerMenuBinding {
	binding, err := resolveViewerMenuBinding(executable, configPath)
	if err != nil {
		fmt.Fprintf(warnings, "warning: tmux viewer menu binding skipped: %v\n", err)
		return nil
	}
	return []tmux.ViewerMenuBinding{binding}
}

// tmuxHasAttachedClient is a package-level seam so dismissStartupDialog's
// attended-session check can be unit-tested without a real tmux. It defaults
// to real exec, mirroring tmuxHasSession/tmuxRenameSession.
var tmuxHasAttachedClient = func(tmuxPath, sessionName string) bool {
	return tmux.HasAttachedClient(context.Background(), tmuxPath, sessionName)
}

// newTempFileAlongside creates a uniquely-named, empty temp file in the
// same directory as path (so a later rename stays on one filesystem),
// chmod'd to perm, and returns its name. The caller is responsible for
// writing content to it and either renaming it into place or removing
// it on failure. Shared by darwin's plist install and Linux's unit
// install — the two were byte-identical apart from the name.
//
// The explicit Chmod matters: os.CreateTemp always creates with 0600
// regardless of any perm the caller might assume, and os.WriteFile does
// not change the mode of a file that already exists. Without it, writing
// the plist/unit content into this temp file and renaming it into place
// would silently downgrade permissions on every reinstall.
func newTempFileAlongside(path string, perm os.FileMode) (string, error) {
	f, err := createTempFile(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return "", err
	}
	name := f.Name()

	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		_ = removeFile(name)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = removeFile(name)
		return "", err
	}
	return name, nil
}

// sessionPollInterval is how often waitForSessionEnd checks the tmux session.
// A package var (not a const) so tests can shorten it.
var sessionPollInterval = 5 * time.Second

var initialBackoff = 5 * time.Second

const (
	maxBackoff  = 60 * time.Second
	stopTimeout = 5 * time.Second

	// quickExitThreshold: elapsed < this triggers a "hard reset" on the
	// assumption the session itself is poison — strip --resume, clear the
	// stored session so the next spawn generates a fresh session ID.
	quickExitThreshold = 15 * time.Second

	// healthyUptimeThreshold: elapsed >= this means the process ran long
	// enough to consider recovered — reset the backoff to initialBackoff.
	// Anything between quickExitThreshold and this keeps growing the backoff.
	healthyUptimeThreshold = 10 * time.Minute

	// exitStderrTailLines: how many trailing stderr lines to copy into
	// <name>-exit.log after a crash.
	exitStderrTailLines = 50
)

// ProcessSpec describes a process for the supervisor to manage.
type ProcessSpec struct {
	Name       string
	ClaudeArgs []string
	WorkDir    string
	Env        map[string]string
	// EnvSecrets are the references behind Env's secret keys; see
	// agent.SpawnRequest.EnvSecrets.
	EnvSecrets map[string]secretenv.Ref
	WebPort    string // Leo web UI port for plugin control commands
	// WebToken is the daemon's API bearer token. The supervised Claude
	// process reads it from LEO_API_TOKEN and the built-in MCP server
	// uses it to authenticate against /api/* and /web/*.
	WebToken string
	// StateDir is where per-process stderr capture + exit-code files are
	// written (typically <home>/state). When empty, capture is skipped.
	StateDir string
	// Adopt asks the supervise loop to re-attach to an already-running tmux
	// session on its first iteration instead of killing and recreating it.
	// See agent.SpawnRequest.Adopt for the rationale.
	Adopt bool
	// Harness is the resolved harness adapter name (e.g. "claude", "codex").
	// Empty means "claude" — old state/records predate this field.
	Harness string
	// Kind identifies which leo primitive this spec represents. Empty means
	// an old state/record that predates this field.
	Kind harness.Kind
	// OpeningPrompt carries the opening turn for non-claude harnesses, whose
	// tmux-TUI driver injects it into the pane via Start rather than passing
	// it as a trailing positional arg. Empty for claude, which uses
	// OpeningBriefPath instead.
	OpeningPrompt string
	// OpeningBriefPath is a claude agent's opening-prompt brief file, already
	// derived and safety-checked from daemon.AgentSpawnSpec.OpeningBriefID by
	// SpawnAgent's resolveOpeningBriefPath before ProcessSpec is ever built —
	// ProcessSpec itself is not persisted, so it carries the resolved path,
	// not the id. When set, buildClaudeShellCmd appends its own
	// $(cat <path>) substitution as the final shell word, AFTER every
	// ClaudeArgs element has already been shell-quoted — this is the only
	// argv content ever emitted unquoted, and it never flows through
	// ClaudeArgs to get there.
	OpeningBriefPath string
	// attentionToken is this launch's attention token, exported to the
	// session as LEO_ATTENTION_TOKEN ("" = launched without hooks). Runtime
	// supervisor state, like primaryPane.
	attentionToken string
	// brief is whether briefs were on when this launch started, exported as
	// LEO_BRIEF=1 so the agent's MCP server lists leo_brief from the start.
	// Runtime supervisor state, like attentionToken.
	brief bool
	// socketPath is the daemon's unix socket, exported as LEO_SOCKET: the
	// context relay and the opencode plugin call it there so the kernel names
	// the caller. Runtime supervisor state, like attentionToken.
	socketPath string
	// primaryPane is the tmux-global pane ID captured at session launch or
	// recovered during adoption. It is intentionally private: it is runtime
	// supervisor state, not caller configuration.
	primaryPane string
	// bridgeEnv is this launch's leo-bridge environment (LEO_BRIDGE_BIN,
	// LEO_BRIDGE_AGENT); nil for a legacy launch, which blanks them.
	bridgeEnv map[string]string
	// codexSocket is this launch's app-server socket, exported as
	// LEO_CODEX_SOCKET for the next daemon to adopt; "" without one.
	codexSocket string
}

// ProcessState tracks the runtime state of a supervised process.
type ProcessState struct {
	Name      string    `json:"name"`
	Status    string    `json:"status"` // "running", "restarting", "stopped"
	StartedAt time.Time `json:"started_at"`
	Restarts  int       `json:"restarts"`
	Ephemeral bool      `json:"ephemeral,omitempty"`
}

// Supervisor manages multiple Claude processes.
type Supervisor struct {
	mu           sync.RWMutex
	states       map[string]*ProcessState
	cancels      map[string]context.CancelFunc // per-process cancel functions for ephemeral agents
	reservations map[string]struct{}           // names atomically claimed by ReserveAgent before SpawnAgent
	identities   map[string]*procIdentity      // live identity handle per ephemeral agent, re-keyed on rename
	ctx          context.Context               // parent context from RunSupervised
	tmuxPath     string
	claudePath   string
	// claudeLookup re-resolves the claude binary on every use, so a CLI
	// installed after the daemon started works without a restart. nil means
	// claudePath is authoritative (tests, and callers that pin a binary).
	claudeLookup func() (string, error)
	// secretEnv resolves an agent's EnvSecrets before each relaunch; the
	// zero value reads the OS secret stores.
	secretEnv  config.Expander
	homePath   string
	configPath string
	// reportCmd is the `<leo> dispatch report` argv attention hooks call back
	// into; nil means the bare `leo` on the agent's PATH.
	reportCmd []string
	// publisher announces agent lifecycle transitions on the observability
	// event bus. nil (the default for every existing caller) makes publish a
	// no-op — see SetPublisher.
	publisher observe.Publisher
	// attention is the per-agent attention store — see SetAttention.
	attention *observe.AttentionStore
	// progress holds agents' advertised tasks — see SetProgress.
	progress *observe.ProgressStore
	// autoCmds tracks agents' long shell commands — see SetAutoCommands.
	autoCmds *observe.AutoCommands
	// bridge is the claude mod bridge (nil: every launch is legacy) — see
	// SetBridge.
	bridge *supervisorBridge
	// codex drives codex agents that run behind an app-server.
	codex supervisorCodex
	// restored is closed once the previous daemon's agents are back; see
	// MarkRestored.
	restored     chan struct{}
	restoredOnce sync.Once
	// starts counts the driver Starts still running.
	starts sync.WaitGroup
	// adoptionKeys maps the bridge key of each surviving session a restart
	// is about to adopt to the agent adopting it — see ReserveAdoptions.
	// Guarded by mu.
	adoptionKeys map[string]string
	// mail keeps agent delivers until their claude takes them — see
	// SetOutbox.
	mail agentMail
	// loops counts the supervise loops SpawnAgent started — see Wait.
	loops sync.WaitGroup
}

// NewSupervisor creates a new process supervisor. The context parameter is
// the parent context shared by every supervised process; it must outlive the
// supervisor and be cancelled at shutdown to drain running processes. Passing
// it at construction time (rather than setting s.ctx later) keeps the field
// invariant under s.mu and eliminates a write-after-publish race.
func NewSupervisor(ctx context.Context) *Supervisor {
	return &Supervisor{
		states:       make(map[string]*ProcessState),
		cancels:      make(map[string]context.CancelFunc),
		reservations: make(map[string]struct{}),
		identities:   make(map[string]*procIdentity),
		adoptionKeys: make(map[string]string),
		restored:     make(chan struct{}),
		ctx:          ctx,
	}
}

// States returns a snapshot of all process states.
// Implements daemon.ProcessStateProvider.
func (s *Supervisor) States() map[string]daemon.ProcessStateInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make(map[string]daemon.ProcessStateInfo, len(s.states))
	for k, v := range s.states {
		result[k] = daemon.ProcessStateInfo{
			Name:      v.Name,
			Status:    v.Status,
			StartedAt: v.StartedAt,
			Restarts:  v.Restarts,
			Ephemeral: v.Ephemeral,
		}
	}
	return result
}

// isStaleLocked reports whether id has been superseded as the live identity
// for name. s.mu must already be held, so the check and the mutation it guards
// happen in one critical section — a check-then-act split would leave exactly
// the window this guard exists to close.
//
// Every supervisor map is keyed by agent NAME, but a name outlives a single
// supervise goroutine: stop-then-respawn (leo agent restart/reset/set-template,
// or an idle-suspend followed by an auto-resume) cancels the old goroutine and
// immediately registers a new generation under the same name. The old goroutine
// is typically parked in waitForSessionEnd at that moment and only notices the
// cancellation up to sessionPollInterval later, by which time every name-keyed
// write it makes lands on its successor. Comparing identity pointers is what
// separates the two generations.
//
// A name with no registered identity is not stale: superviseProcess is callable
// outside SpawnAgent (tests, any future non-agent spec), and those callers have
// no successor to protect. That fallback is safe here because the only
// state-bearing map, s.states, is deleted in the same critical section as
// s.identities — a name with no identity has no state left to stomp either.
func (s *Supervisor) isStaleLocked(name string, id *procIdentity) bool {
	cur, ok := s.identities[name]
	return ok && cur != id
}

// setState updates name's status, but only while id is still the live
// generation for that name — see isStaleLocked. A stale goroutine's final
// setState(name, "stopped") would otherwise mark its successor's running
// agent as stopped everywhere the daemon reports status (the attach picker,
// `leo agent list`, the web UI, /api/v1/state).
func (s *Supervisor) setState(name string, id *procIdentity, status string) {
	s.mu.Lock()
	st, ok := s.states[name]
	if !ok || s.isStaleLocked(name, id) {
		s.mu.Unlock()
		return
	}
	st.Status = status
	restarts := st.Restarts
	s.mu.Unlock()

	wireStatus, wake := observe.AgentDormancy(status, false)
	s.publish(observe.Event{
		Type: observe.EventAgentStateChanged,
		Payload: &observe.AgentStateChangedPayload{
			Agent:         name,
			Status:        wireStatus,
			Restarts:      restarts,
			WakeOnMessage: wake,
		},
	})
}

func (s *Supervisor) initState(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.states[name]; ok {
		// Preserve fields (e.g. Ephemeral) set before superviseProcess starts
		existing.Status = "starting"
		existing.StartedAt = time.Now()
		return
	}
	s.states[name] = &ProcessState{
		Name:      name,
		Status:    "starting",
		StartedAt: time.Now(),
	}
}

// incrementRestarts bumps name's restart counter, subject to the same
// generation guard as setState: a stale goroutine must not inflate its
// successor's restart count.
func (s *Supervisor) incrementRestarts(name string, id *procIdentity) {
	s.mu.Lock()
	st, ok := s.states[name]
	if !ok || s.isStaleLocked(name, id) {
		s.mu.Unlock()
		return
	}
	st.Restarts++
	st.StartedAt = time.Now()
	restarts := st.Restarts
	status := st.Status
	s.mu.Unlock()

	wireStatus, wake := observe.AgentDormancy(status, false)
	s.publish(observe.Event{
		Type: observe.EventAgentStateChanged,
		Payload: &observe.AgentStateChangedPayload{
			Agent:         name,
			Status:        wireStatus,
			Restarts:      restarts,
			WakeOnMessage: wake,
		},
	})
}

// ReserveAgent atomically claims a name so subsequent concurrent spawns hit a
// collision error without waiting for slow pre-spawn work (git fetch, worktree
// add). Pair with ReleaseAgent on any failure before SpawnAgent, or let
// SpawnAgent consume the reservation on success.
func (s *Supervisor) ReserveAgent(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.states[name]; exists {
		return fmt.Errorf("process %q already exists", name)
	}
	if _, reserved := s.reservations[name]; reserved {
		return fmt.Errorf("process %q already reserved", name)
	}
	s.reservations[name] = struct{}{}
	return nil
}

// ReleaseAgent drops a reservation made by ReserveAgent. Safe to call on a
// name that was never reserved (no-op) so callers don't need to track state.
func (s *Supervisor) ReleaseAgent(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.reservations, name)
}

// SpawnAgent starts an ephemeral process managed by the supervisor.
// The process is not persisted to config — it lives only in memory.
// Implements daemon.AgentManager.
func (s *Supervisor) SpawnAgent(spec daemon.AgentSpawnSpec) error {
	// Resolved and safety-checked before any state mutation: a spec carrying
	// an opening-prompt brief id that fails validation must refuse the
	// launch outright, not silently drop the prompt and proceed (spec.
	// OpeningBriefID can originate from a persisted, and therefore
	// untrusted, agentstore record — see resolveOpeningBriefPath).
	openingBriefPath, err := resolveOpeningBriefPath(s.homePath, spec.Name, spec.OpeningBriefID)
	if err != nil {
		return err
	}
	// Adopting a surviving session never needs the claude binary; a fresh
	// launch resolves it itself (see superviseProcess), so only a spawn that
	// will launch now fails fast on a missing claude.
	claudePath := s.claudePath
	if !spec.Adopt {
		var err error
		if claudePath, err = s.claudeFor(spec.Harness); err != nil {
			return err
		}
	}
	hooked := spawnHooked(driverFor(spec.Harness), s.homePath, spec.Name, spec.Adopt)
	s.mu.Lock()
	if _, exists := s.states[spec.Name]; exists {
		s.mu.Unlock()
		return fmt.Errorf("process %q already exists", spec.Name)
	}
	if s.ctx == nil {
		s.mu.Unlock()
		return fmt.Errorf("supervisor not initialized (no context)")
	}
	// Consume any reservation so the name is owned by states from here on.
	delete(s.reservations, spec.Name)
	// A hooked agent is unknown from the moment it is visible: set before
	// states/identities publish it and before agent_spawned, not after the
	// launch goroutine's tmux round-trip.
	if hooked {
		// An adopted launch keeps the at-rest attention it had before the
		// daemon restarted, when it is the same launch (token match).
		restored := spec.Adopt && s.attention.Restore(spec.Name, storedAttentionToken(s.homePath, spec.Name))
		if !restored {
			s.attention.Set(spec.Name, observe.AttentionUnknown)
		}
	}

	childCtx, cancel := context.WithCancel(s.ctx) // #nosec G118 -- cancel stored in s.cancels, called by StopAgent
	s.cancels[spec.Name] = cancel
	s.states[spec.Name] = &ProcessState{
		Name:      spec.Name,
		Status:    "starting",
		StartedAt: time.Now(),
		Ephemeral: true,
	}
	id := newProcIdentity(spec.Name, spec.ClaudeArgs)
	id.harness = spec.Harness
	if usesCodexAppServer(spec.Harness, spec.Env) {
		id.codex = newCodexSlot()
	}
	s.identities[spec.Name] = id
	s.codex.announceSpawnLocked()
	spawnedAt := s.states[spec.Name].StartedAt
	s.mu.Unlock()

	// A resumed agent (agent.SpawnRequest.Resumed) already exists from a
	// consumer's point of view — Manager.Stop announced it going dormant via
	// EventAgentStopped, not leaving for good — so this respawn is a state
	// transition back, not a new agent appearing. Publishing agent_spawned
	// here would make a stream-only consumer treat a resume as a brand-new
	// agent (wrong).
	if spec.Resumed {
		s.publish(observe.Event{
			Type: observe.EventAgentStateChanged,
			Payload: &observe.AgentStateChangedPayload{
				Agent:  spec.Name,
				Status: observe.StatusStarting,
			},
		})
	} else {
		s.publish(observe.Event{
			Type: observe.EventAgentSpawned,
			Payload: &observe.AgentSpawnedPayload{
				Agent: s.spawnedAgentView(spec, spawnedAt),
			},
		})
	}

	procSpec := ProcessSpec{
		Name:             spec.Name,
		ClaudeArgs:       spec.ClaudeArgs,
		WorkDir:          spec.WorkDir,
		Env:              spec.Env,
		EnvSecrets:       spec.EnvSecrets,
		WebPort:          spec.WebPort,
		WebToken:         spec.WebToken,
		Adopt:            spec.Adopt,
		Harness:          spec.Harness,
		Kind:             harness.KindAgent,
		OpeningPrompt:    spec.OpeningPrompt,
		OpeningBriefPath: openingBriefPath,
	}
	// Read here, as the go statement this replaced did, not in the loop.
	tmuxPath, homePath := s.tmuxPath, s.homePath
	s.loops.Go(func() {
		superviseProcess(childCtx, tmuxPath, claudePath, procSpec, homePath, s, id)
	})
	return nil
}

// currentClaudePath is the claude binary a launch now would use: looked up
// afresh when a lookup is configured, else the pinned claudePath.
func (s *Supervisor) currentClaudePath() (string, error) {
	if s.claudeLookup == nil {
		return s.claudePath, nil
	}
	return s.claudeLookup()
}

// claudeFor resolves the claude binary for a spawn. Only the claude harness
// needs it: any other harness resolves its own binary, so a missing claude
// never blocks it.
func (s *Supervisor) claudeFor(harnessName string) (string, error) {
	if harnessName != "" && harnessName != "claude" {
		return s.claudePath, nil
	}
	return s.currentClaudePath()
}

// ClaudeAvailable reports whether a launch on harnessName could start now: for
// claude, whether the CLI resolves. Callers about to replace a live agent
// check it before stopping the agent. See agent.Manager.
func (s *Supervisor) ClaudeAvailable(harnessName string) error {
	_, err := s.claudeFor(harnessName)
	return err
}

// Wait blocks until every supervise loop SpawnAgent started has returned.
// It stops none of them: cancel the Supervisor's context (or stop each
// agent) first. Nothing may SpawnAgent once Wait has begun.
func (s *Supervisor) Wait() {
	s.loops.Wait()
}

// StopAgent stops an ephemeral process and cleans up its tmux session,
// announcing the agent as gone (observe.EventAgentStopped). wakeOnMessage is
// forwarded verbatim onto the published payload's WakeOnMessage field — the
// caller (agent.Manager.Stop) is the one place that knows whether this stop
// is a dormancy transition an inbound message may reverse, or a transient
// kill ahead of a reset/restart/switch respawn, so it decides the value;
// this method never infers it.
func (s *Supervisor) StopAgent(name string, wakeOnMessage bool) error {
	if err := s.stopAgentProcess(name); err != nil {
		return err
	}
	// After stopAgentProcess dropped the identity, so the dying supervise
	// goroutine can no longer mark this generation errored (or register a
	// token) behind us. Unregister first so a late in-flight hook cannot
	// overwrite unknown.
	// The auto-command launch is dropped first, while its token still
	// resolves to the agent.
	s.autoCommands().DropAgent(name)
	s.attentionStore().UnregisterAgent(name)
	// Running work dies with the launch (a restart or reset is a stop too);
	// failed tasks survive until dismissed or the agent is deleted.
	s.progressStore().RemoveNonFailed(name)
	// No launch is live any more, so no adopt may revive a token.
	if err := agentstore.ClearAttentionToken(s.homePath, name, storedAttentionToken(s.homePath, name)); err != nil {
		fmt.Fprintf(os.Stderr, "[%s] clearing attention token: %v\n", name, err)
	}
	s.attentionStore().SetIfTracked(name, observe.AttentionUnknown)
	s.publish(observe.Event{
		Type: observe.EventAgentStopped,
		Payload: &observe.AgentStoppedPayload{
			Agent:         name,
			WakeOnMessage: wakeOnMessage,
		},
	})
	return nil
}

const (
	// killSessionAttempts is how many times killSession issues kill-session
	// before giving up and warning. tmux kills are synchronous, so a survivor
	// means something structural (a wedged server) rather than slowness — a
	// couple of retries is the useful range, not a long poll.
	killSessionAttempts = 3
	// killSessionRetryDelay spaces those attempts out just enough for a busy
	// tmux server to finish whatever blocked the first one.
	killSessionRetryDelay = 250 * time.Millisecond
)

// stopWarnLog is where killSession's give-up warning goes. A package var so
// tests can capture it.
var stopWarnLog io.Writer = os.Stderr

// killSession kills sessionName and verifies it is gone, retrying up to
// killSessionAttempts times. tmux's own exit status is not a reliable signal
// (killing an already-dead session is an error too), so success is defined by
// the session no longer existing. A survivor is logged rather than returned:
// the caller must finish tearing its bookkeeping down either way, since a
// wedged tmux server must not leave an agent permanently unmanageable.
//
// Log-only is deliberate. Returning an error here would have to travel through
// StopAgent, whose callers (agent.Manager's Stop/Reset/Restart, the template
// switch) all read a non-nil error as "teardown failed"
// and skip the record cleanup or respawn that follows — trading a rare,
// already-degraded tmux state for a common-path regression. The daemon log is
// where a wedged-tmux anomaly belongs.
func killSession(tmuxPath, sessionName, agentName string) {
	for attempt := 1; attempt <= killSessionAttempts; attempt++ {
		exec.Command(tmuxPath, tmux.Args("kill-session", "-t", tmux.Target(sessionName))...).Run() //nolint:errcheck
		if !tmuxHasSession(tmuxPath, sessionName) {
			return
		}
		if attempt < killSessionAttempts {
			time.Sleep(killSessionRetryDelay)
		}
	}
	fmt.Fprintf(stopWarnLog, "warning: agent %q stopped but its tmux session %q survived %d kill attempts — it may still be running; kill it manually\n",
		agentName, sessionName, killSessionAttempts)
}

// stopAgentProcess cancels the ephemeral process's context, kills its tmux
// session, and removes it from every live-state map. StopAgent's sole helper.
func (s *Supervisor) stopAgentProcess(name string) error {
	s.mu.Lock()
	st, exists := s.states[name]
	if !exists {
		s.mu.Unlock()
		return fmt.Errorf("agent %q not found", name)
	}
	if !st.Ephemeral {
		s.mu.Unlock()
		return fmt.Errorf("%q is not an ephemeral agent", name)
	}
	cancel, hasCancel := s.cancels[name]
	id := s.identities[name]
	s.mu.Unlock()

	if hasCancel {
		cancel()
	}

	// Kill the tmux session, and make sure it actually died. This is the only
	// teardown there is: the supervise goroutine no longer kills on a
	// cancel (see waitForSessionEnd), so a kill
	// that silently failed here would strand a live harness process — leo
	// forgets the agent entirely while its session keeps running and answering
	// on its channels.
	killSession(s.tmuxPath, agent.SessionName(name), name)
	// Its claude is gone: queued commands must not reach a successor.
	s.forgetBridge(id)
	// The app-server outlives a pane by a moment. A caller may respawn, or
	// clear the stored thread, as soon as this returns.
	s.stopCodex(id)

	s.mu.Lock()
	delete(s.states, name)
	delete(s.cancels, name)
	delete(s.identities, name)
	s.mu.Unlock()

	return nil
}

// RenameAgent renames a running ephemeral agent with zero process restart. It
// renames the tmux session, swaps the live identity handle (so the supervise
// goroutine follows the new name), and re-keys the states/cancels/identities
// maps. A non-running agent (mid-restart) returns a retryable error so callers
// do not race the goroutine's create window.
func (s *Supervisor) RenameAgent(oldName, newName string) error {
	s.mu.Lock()

	st, ok := s.states[oldName]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("agent %q not found", oldName)
	}
	if !st.Ephemeral {
		s.mu.Unlock()
		return fmt.Errorf("%q is not an ephemeral agent", oldName)
	}
	if st.Status != "running" {
		s.mu.Unlock()
		return fmt.Errorf("agent %q is %s, not running; retry once it settles", oldName, st.Status)
	}
	if _, exists := s.states[newName]; exists {
		s.mu.Unlock()
		return fmt.Errorf("agent %q already exists", newName)
	}
	if _, reserved := s.reservations[newName]; reserved {
		s.mu.Unlock()
		return fmt.Errorf("agent %q is reserved", newName)
	}
	id, ok := s.identities[oldName]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("agent %q has no identity handle", oldName)
	}

	// The agent's undelivered messages move with the name, under the mail
	// lock, so a deliver settling meanwhile clears them under one name or
	// the other, never neither.
	s.mail.mu.Lock()
	if err := s.renameMailLocked(oldName, newName); err != nil {
		s.mail.mu.Unlock()
		s.mu.Unlock()
		return fmt.Errorf("moving undelivered messages: %w", err)
	}
	// Hold the identity write-lock across the tmux rename + name swap so the
	// watcher's RLock observes either (old,old) or (new,new), never a crossed
	// state. tmux rename-session keeps the running pane alive.
	id.mu.Lock()
	if err := tmuxRenameSession(s.tmuxPath, agent.SessionName(oldName), agent.SessionName(newName)); err != nil {
		id.mu.Unlock()
		if undoErr := s.renameMailLocked(newName, oldName); undoErr != nil {
			fmt.Fprintf(os.Stderr, "[%s] warning: undelivered messages left under %s after a failed rename: %v\n", oldName, newName, undoErr)
		}
		s.mail.mu.Unlock()
		s.mu.Unlock()
		return fmt.Errorf("renaming tmux session: %w", err)
	}
	id.renameLocked(newName)
	id.mu.Unlock()
	s.mail.mu.Unlock()
	s.renameAdoptionLocked(oldName, newName)

	st.Name = newName
	s.states[newName] = st
	s.cancels[newName] = s.cancels[oldName]
	s.identities[newName] = id
	delete(s.states, oldName)
	delete(s.cancels, oldName)
	delete(s.identities, oldName)
	restarts := st.Restarts
	startedAt := st.StartedAt
	s.mu.Unlock()

	// Announce the rename as the old name leaving and the new name
	// appearing, in that order, so a consumer's view transitions cleanly
	// rather than momentarily holding both names live. Without this, a
	// stream-only consumer keeps the old name forever as a frozen ghost and
	// never learns the new one exists — RenameAgent used to re-key its
	// internal maps in complete silence.
	//
	// The agentstore record is re-keyed by the caller (agent.Manager.Rename)
	// only *after* this returns, so it is still filed under oldName here —
	// Template/Repo/Branch/Model are left zero-valued rather than guessed,
	// matching spawnedAgentView's own degrade-gracefully contract.
	s.publish(observe.Event{
		Type:    observe.EventAgentStopped,
		Payload: &observe.AgentStoppedPayload{Agent: oldName},
	})
	renamed := observe.Agent{
		Name:      newName,
		Status:    observe.StatusRunning,
		Restarts:  restarts,
		StartedAt: startedAt,
	}
	renamed.Environments, renamed.EnvironmentsSource, renamed.EnvironmentError = s.environmentsViewOf(oldName)
	renamed.Brief = s.storedBrief(oldName)
	s.publish(observe.Event{
		Type:    observe.EventAgentSpawned,
		Payload: &observe.AgentSpawnedPayload{Agent: renamed},
	})
	return nil
}

// EphemeralAgents returns a snapshot of all ephemeral agent states.
func (s *Supervisor) EphemeralAgents() map[string]daemon.ProcessStateInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make(map[string]daemon.ProcessStateInfo)
	for k, v := range s.states {
		if v.Ephemeral {
			result[k] = daemon.ProcessStateInfo{
				Name:      v.Name,
				Status:    v.Status,
				StartedAt: v.StartedAt,
				Restarts:  v.Restarts,
				Ephemeral: true,
			}
		}
	}
	return result
}

// HarnessOf returns name's harness adapter name ("" means claude, and an
// unknown name).
func (s *Supervisor) HarnessOf(name string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if id, ok := s.identities[name]; ok {
		return id.harness
	}
	return ""
}

// Start spawns a supervised leo service process in the background and writes a PID file.
func Start(sc ServiceConfig) error {
	pidFile := PidPath(sc.WorkDir)

	// Check if already running
	if pid, err := readPid(pidFile); err == nil {
		if isRunning(pid) {
			return fmt.Errorf("already running (pid %d)", pid)
		}
		// Stale PID file, clean up
		_ = removeFile(pidFile)
	}

	// Ensure state directory exists
	stateDir := filepath.Dir(pidFile)
	if err := mkdirAll(stateDir, 0750); err != nil {
		return fmt.Errorf("creating state directory: %w", err)
	}

	// Open log file. Rotation is handled inside the supervised child
	// via installLogRotator, which replaces this fd with a pipe feeding
	// a size-based rotating writer.
	logFile, err := openLogFile(sc.LogPath)
	if err != nil {
		return fmt.Errorf("opening log file: %w", err)
	}
	defer logFile.Close()

	pid, err := startProcess(sc.LeoPath, sc.ConfigPath, sc.WorkDir, logFile)
	if err != nil {
		return fmt.Errorf("starting process: %w", err)
	}

	if err := writeFile(pidFile, []byte(strconv.Itoa(pid)), 0600); err != nil {
		return fmt.Errorf("writing pid file: %w", err)
	}

	return nil
}

// Stop sends SIGTERM to the supervised process, waits, then SIGKILL if needed.
func Stop(workDir string) error {
	pidFile := PidPath(workDir)

	pid, err := readPid(pidFile)
	if err != nil {
		return fmt.Errorf("not running (no pid file)")
	}

	if !isRunning(pid) {
		_ = removeFile(pidFile)
		return fmt.Errorf("not running (stale pid file cleaned up)")
	}

	proc, err := findProcess(pid)
	if err != nil {
		_ = removeFile(pidFile)
		return fmt.Errorf("process %d not found", pid)
	}

	// Send SIGTERM
	if err := proc.Signal(syscall.SIGTERM); err != nil {
		_ = removeFile(pidFile)
		return fmt.Errorf("process %d not running", pid)
	}

	// Wait for graceful shutdown
	deadline := time.After(stopTimeout)
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-deadline:
			// Force kill
			_ = proc.Signal(syscall.SIGKILL)
			_ = removeFile(pidFile)
			return nil
		case <-ticker.C:
			if !isRunning(pid) {
				_ = removeFile(pidFile)
				return nil
			}
		}
	}
}

// Status returns a human-readable status string for the background process.
func Status(workDir string) (string, error) {
	pidFile := PidPath(workDir)

	pid, err := readPid(pidFile)
	if err == nil {
		if isRunning(pid) {
			return fmt.Sprintf("running (pid %d)", pid), nil
		}
		// Stale PID file
		_ = removeFile(pidFile)
	}

	// No valid PID file — check if the daemon IPC socket is alive
	if daemon.IsRunning(workDir) {
		return "running (daemon)", nil
	}

	return "stopped", nil
}

// RunSupervisedOptions bundles RunSupervised's parameters. Grouped into a
// struct (rather than growing the positional-string signature further) once
// Version was added — see RunSupervised's doc comment.
type RunSupervisedOptions struct {
	// LookClaude re-resolves the claude binary each time something needs it,
	// so the daemon starts without claude and picks it up once installed. nil
	// pins ClaudePath instead.
	LookClaude func() (string, error)
	ClaudePath string
	HomePath   string
	ConfigPath string
	// WebToken is the daemon's API bearer token, propagated to the
	// agent.Manager and the RestoreAgents path so restored/respawned agents
	// can authenticate against the daemon's web API.
	WebToken string
	// Version is the leo build version (internal/cli.Version, ldflags-
	// injected). Threaded through to web.WithVersion so GET /api/v1/state
	// can report Snapshot.LeoVersion. internal/cli owns Version and imports
	// internal/web, so it can't be read back from here — the CLI passes it
	// down explicitly instead. Empty is safe: the web layer just reports "".
	Version string
	// Executable resolves the leo binary whose path the daemon persists
	// (hooks, MCP config, tmux key bindings, bridge env). nil means
	// os.Executable; a managed install passes its stable self_path.
	Executable func() (string, error)
	// TmuxPath is the managed marker's tmux_path; empty when unmanaged.
	TmuxPath string
	// Env holds variables applied to the daemon's own process environment
	// before anything launches, so agents inherit them (a managed install's
	// marker env). They override inherited values.
	Env map[string]string
}

// RunSupervised starts the leo daemon: the web UI, cron scheduler, and the
// daemon IPC server, then restores + supervises ephemeral agents (each in
// its own tmux session with a restart loop). It no longer starts any
// config-declared "processes" — agents are the only supervised primitive.
func RunSupervised(opts RunSupervisedOptions) error {
	if err := scrubDispatchIdentity(); err != nil {
		return err
	}
	return supervisedExecFn(opts)
}

// scrubDispatchIdentity drops a dispatch identity the daemon inherited from
// the shell that launched it (e.g. `leo service` or `make e2e` run inside a
// dispatch pane). Every child the daemon spawns — its tmux server, one-shot
// task runs, headless dispatches — starts from os.Environ(), and any of them
// running `leo dispatch report` would otherwise act for the caller's run.
// The daemon itself never reads these vars; it gets its config via
// RunSupervisedOptions.ConfigPath. sessionEnvArgs still blanks them per
// session as defence in depth.
func scrubDispatchIdentity() error {
	for _, k := range append(append([]string{codexSocketEnv}, dispatchIdentityEnvKeys...), bridgeEnvKeys...) {
		if err := os.Unsetenv(k); err != nil {
			return fmt.Errorf("scrubbing inherited %s: %w", k, err)
		}
	}
	return nil
}

func defaultSupervisedExec(opts RunSupervisedOptions) error {
	claudePath, homePath, configPath, webToken := opts.ClaudePath, opts.HomePath, opts.ConfigPath, opts.WebToken
	// Timestamped lines: the startup log is how a stall is located after the fact.
	logger := log.New(os.Stderr, "", log.LstdFlags)
	timer := startup.New(time.Now, logger.Printf)
	// Registered first so it runs last: a stalled shutdown step can still be
	// dumped. stopDump is replaced once the handler is installed.
	stopDump := func() {}
	defer func() { stopDump() }()
	// Process-local, so harmless for a daemon that then loses the lock. Runs
	// before the locale fix-up and any tmux or agent launch, which inherit it.
	if err := managed.ApplyEnv(opts.Env, setenvFn); err != nil {
		return err
	}
	// First thing, before the log rotator, tmux or the socket: a daemon that
	// loses the lock must not unlink the winner's leo.sock or touch its logs.
	// The lock step's line is logged once the rotator is installed (below),
	// so it reaches service.log like every other startup line; a losing
	// daemon logs it to stderr only. Its duration then also covers the
	// microseconds of dump, locale and rotator setup.
	logLockStep := sync.OnceFunc(timer.Step("lock"))
	defer logLockStep()
	releaseLock, err := AcquireDaemonLock(filepath.Join(homePath, "state"))
	if err != nil {
		logLockStep()
		return err
	}
	defer func() { _ = releaseLock() }()
	// Installed before tmux, the socket and web.New, so a stall in any of them
	// can be dumped with `leo service dump`.
	stopDump = installGoroutineDump(filepath.Join(homePath, "state"), time.Now, logger.Printf)
	localeEnv := os.Environ()
	if warning := env.UTF8LocaleWarning(localeEnv); warning != "" {
		fmt.Fprintf(os.Stderr, "warning: %s\n", warning)
	}
	for _, entry := range env.EnsureUTF8Locale(localeEnv) {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if err := os.Setenv(key, value); err != nil {
			return fmt.Errorf("setting daemon locale environment: %w", err)
		}
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()

	// Route our own stdout/stderr through a size-based rotating writer.
	// Fails open — if setup fails, writes keep going to the existing fd.
	if closer, err := installLogRotator(LogPathFor(homePath)); err != nil {
		fmt.Fprintf(os.Stderr, "warning: log rotation setup failed: %v\n", err)
	} else {
		defer func() { _ = closer.Close() }()
	}
	logLockStep()

	executable := opts.Executable
	if executable == nil {
		executable = os.Executable
	}

	// Find tmux early so we can cache it
	stepDone := timer.Step("tmux server")
	tmuxPath, err := resolveDaemonTmux(opts.TmuxPath, os.Stderr)
	if err != nil {
		return err
	}

	// Ensure leo's dedicated tmux socket is backed by a foreground server
	// leo itself started (rather than tmux's own auto-daemonized one), so
	// agent sessions inherit macOS Local Network responsibility from the
	// signed leo binary. Must run before RestoreAgents/any supervise loop
	// issues a new-session. Fail-open: a daemonized fallback server is worse
	// than a dead daemon, so a failure here only warns.
	menuBindings := resolveViewerMenuBindings(executable, configPath, os.Stderr)
	if err := tmux.EnsureForegroundServer(tmuxPath, menuBindings...); err != nil {
		fmt.Fprintf(os.Stderr, "warning: foreground tmux server setup failed: %v\n", err)
	} else {
		go tmux.SuperviseForegroundServer(ctx, tmuxPath, menuBindings...)
	}
	stepDone()

	supervisor := NewSupervisor(ctx)
	supervisor.tmuxPath = tmuxPath
	supervisor.claudePath = claudePath
	supervisor.claudeLookup = opts.LookClaude
	supervisor.homePath = homePath
	supervisor.configPath = configPath
	supervisor.reportCmd = reportCmdFor(executable)
	// Before anything can start an agent, which the socket and the web UI can
	// do ahead of the restore.
	earlierCodexLaunches := supervisor.codexLaunches()

	stepDone = timer.Step("observability")
	// One presence store for the socket, the web server and the push
	// notifier: a Mac's claim on any of them holds iOS push.
	presenceStore := presence.New()
	obs := wireObservability(ctx, supervisor, tmuxPath, presenceStore.Active)
	// Registered right after the store exists, so it runs last: the daemon
	// does not exit until the attention file's final write has landed (or the
	// bound passes), picking up even a hook that arrived during shutdown.
	// cancel first: on a non-signal exit ctx is still live here (its own
	// deferred cancel runs later), and the writer only exits once ctx ends.
	defer func() {
		cancel()
		awaitAttentionFlush(obs.Attention, time.After)
	}()
	stepDone()
	// Leo Chat's store; nil (chat off, logged) when it cannot open. Closed
	// after srv.Shutdown, whose defer is registered later.
	stepDone = timer.Step("chat open")
	obs.Chat, obs.ChatAttachments = openChat(homePath)
	stepDone()
	if obs.Chat != nil {
		defer func() { _ = obs.Chat.Close() }()
	}
	obs.Sidebar = openSidebarLayout(homePath, obs.RunLog)

	// Start daemon IPC server with process state provider
	sockPath := filepath.Join(homePath, "state", "leo.sock")
	stepDone = timer.Step("daemon wiring")
	// The claude mod bridge: the hub is served on the socket's
	// /api/bridge/* routes and reachable through srv.Bridge() by the call
	// sites that deliver through it; the launcher plans bridged claude
	// launches for the supervisor and for dispatches.
	bridgeHub, bridgeLauncher := wireBridge(supervisor, homePath, opts.Version, executable, nil)
	// Resolved once: every agent, task and dispatch this daemon launches runs
	// this same binary's MCP server, never whichever leo is first on PATH.
	leoMCP := leomcp.ResolveServer(executable, os.Stderr)
	srv := daemon.New(sockPath, configPath, supervisor,
		// One client-tools relay for the socket and the web server, so an app
		// on either listener sees the same tools and calls.
		daemon.WithClientTools(newClientToolsRelay(homePath, obs.Bus)),
		daemon.WithLeoMCP(leoMCP),
		daemon.WithTmuxPath(tmuxPath),
		daemon.WithBridge(bridgeHub),
		daemon.WithBridgeLaunches(bridgeLauncher, supervisor.BridgeRouter()),
		daemon.WithCodexRouter(supervisor.CodexRouter()),
		// One sampler for both machine routes, so they share the 1s cache
		// and the CPU baseline. Disk is reported for the state dir.
		daemon.WithMachineStats(machine.NewSampler(machine.NewProbe(filepath.Dir(sockPath)))),
		daemon.WithPresence(presenceStore),
		daemon.WithStartupTimer(timer),
		// The SIGUSR1 handler is installed above, so /health may say it is safe
		// for `leo service dump` to signal this daemon.
		daemon.WithGoroutineDump())
	srv.SetParentContext(ctx)
	// Threaded into web.New's extra Options by StartWeb — see
	// daemon.Server.SetObservability's doc comment.
	obs.wireDaemon(srv, opts.Version)
	srv.SetTurns(newTurnsService(homePath, func() (*config.Config, error) { return config.Load(configPath) }, srv.DispatchWork, obs.Bus))
	// SetLogPath before Start/StartWeb so the Service page's log tail knows
	// where to read from — service is the only package that can compute
	// this path (LogPathFor) without an import cycle through daemon -> web.
	srv.SetLogPath(LogPathFor(homePath))
	srv.SetClaudeLookup(opts.LookClaude)
	// Wire the router's injector/aborter to the tmux path directly. Every
	// persistent-task delivery target is an agent tmux session now (Task 1-3
	// of the sessions->agents collapse); non-claude ephemeral agents don't
	// yet have a harness-aware injection dispatch table of their own, so
	// this stays the single fallback for every tmux session.
	srv.SetInjector(supervisor.codexTaskInjector(taskInjector(bridgeHub, supervisor.BridgeRouteForSession, DefaultTaskBridgeSettle, taskPaste(tmuxPath), supervisor.QueueDeliverForSession)))
	srv.SetAborter(func(tmuxSession string) error {
		return tmux.AbortPrompt(context.Background(), tmuxPath, tmuxSession)
	})
	// Best-effort: drop settings spill files (which can hold credentials) of
	// agents that no longer have a record, such as the old name of an agent
	// renamed while live. Runs before srv.Start so it can never race a spawn
	// arriving over IPC and delete that agent's fresh spill file.
	agent.SweepSettingsSpills(homePath)
	// Best-effort: drop opening-prompt brief files an agent record no longer
	// references — e.g. a Start/Restart cleared OpeningBriefID after
	// rebuilding ClaudeArgs fresh (see agent.resolveOpeningPrompt).
	agent.SweepOpeningPromptBriefs(homePath)
	// Graceful restart: the CLI drains busy agents through the socket's
	// /drain routes before it restarts the daemon.
	srv.SetDrain(newDrainManager(srv, supervisor, tmuxPath, homePath))
	// A follower pulls its lead's shared config on a schedule; on a host
	// without a follow block the loop idles until a reload adds one.
	followLoop := follow.NewLoop(func() (*config.Config, error) { return config.Load(configPath) }, srv.ReloadConfig)
	srv.SetFollower(followLoop)
	stepDone()
	stepDone = timer.Step("IPC listen")
	// moveMover settles moves a previous daemon left fenced, once restore is
	// done (nil when the IPC server failed to start).
	var moveMover *agentmove.Mover
	err = srv.Start()
	stepDone()
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: daemon server failed to start: %v\n", err)
	} else {
		defer func() { _ = srv.Shutdown() }()
		fmt.Fprintf(os.Stdout, "daemon IPC server listening on %s\n", sockPath)

		// Build the agent.Manager shared by web, daemon, and CLI handlers.
		stepDone = timer.Step("agent manager")
		cfgLoader := func() (*config.Config, error) { return config.Load(configPath) }
		agentMgr := agent.New(cfgLoader, supervisor, tmuxPath, webToken)
		agentMgr.SetLeoMCP(leoMCP)
		obs.wireManager(agentMgr, cfgLoader)
		// A bridged claude gets its opening prompt over the bridge, so a
		// spawn need not hold it to the argv limit.
		agentMgr.SetBridgeCapable(supervisor.BridgeCapable)
		agentMgr.SetBridgeStatus(supervisor.BridgeStatus)
		// Until restore finishes (MarkReady below), an unrestored agent
		// reports "restoring" rather than "stopped".
		agentMgr.SetReadiness(srv.Ready)
		srv.SetAgentManager(agentMgr)
		if obs.Sidebar != nil {
			srv.SetSectionRules(agent.SectionRules{Placer: sectionPlacer(obs.Sidebar, cfgLoader), Agents: agentMgr.List})
		}
		// `leo agent move` / `copy`: the destination verbs (move-receive)
		// and the source jobs, which serve a local copy's verbs in-process.
		moveReceiver := agentmove.NewReceiver(cfgLoader, agentMgr, opts.Version)
		srv.SetMoveReceiver(moveReceiver)
		moveProber := newDrainProber(supervisor, tmuxPath, nil, drainLogf)
		moveMover = agentmove.NewMover(cfgLoader, agentMgr, moveProber, moveReceiver.Handle)
		srv.SetMoveJobs(agentmove.NewJobs(moveMover))
		// The ensure-exists task-delivery path (config.ResolveTaskTarget +
		// runPersistent) needs the same agent.Manager to spawn/resume targets
		// before injection. agentMgr already satisfies daemon.EnsureAgentManager
		// (Live/Stopped/Wakeable/Start/SpawnFromTemplate).
		srv.SetEnsurer(daemon.NewAgentEnsurer(agentMgr))

		// Idle sweep: stops ephemeral agents that have gone idle past their
		// configured interval, marked WakeOnMessage=true so an inbound
		// message can auto-resume them (see Manager.Stop). Runs for the
		// daemon's lifetime; ctx cancellation stops it.
		go runIdleSweep(ctx, supervisor, agentMgr, tmuxPath, homePath)
		go followLoop.Run(ctx)
		stepDone()

		// Start web UI if enabled
		stepDone = timer.Step("web")
		if cfg, err := config.Load(configPath); err == nil {
			if err := srv.StartWeb(cfg, agentMgr); err != nil {
				fmt.Fprintf(os.Stderr, "warning: web UI failed to start: %v\n", err)
			} else {
				// An operator stop or delete ends the agent's open chat asks.
				agentMgr.SetGoneHook(srv.AgentGone)
			}
		}
		stepDone()
	}

	// Restore ephemeral agents from previous run
	stepDone = timer.Step("RestoreAgents")
	var restoreOpts []RestoreOption
	if cfg, err := config.Load(configPath); err != nil {
		fmt.Fprintf(os.Stderr, "warning: restoring agents without checking their named environments: %v\n", err)
	} else {
		restoreOpts = append(restoreOpts, WithRestoreConfig(cfg))
	}
	if obs.Sidebar != nil {
		restoreOpts = append(restoreOpts, WithRestoreNameObserver(sidebarObserver(obs.Sidebar)))
	}
	restoring := pendingRestores(homePath)
	restored := RestoreAgents(homePath, tmuxPath, webToken, supervisor, leoMCP, restoreOpts...)
	supervisor.MarkRestored()
	stepDone()
	if restored > 0 {
		fmt.Fprintf(os.Stdout, "restored %d ephemeral agent(s)\n", restored)
	}
	// Unconditional — even with nothing restored, or an IPC server that
	// failed to start — so /health never reports not-ready forever.
	// `leo update` and `leo service restart` wait on this before asking the
	// daemon about agents (daemon.WaitReady).
	srv.MarkReady()
	// Reconciling what the previous daemon's dispatches left (worktree
	// cleanup, terminal records' panes, run files) runs in the background
	// from here on, never before ready.
	srv.StartRestartReconcile()
	// Also off the startup path, and after the restore has adopted the
	// launches that survived.
	go supervisor.sweepCodexLaunches(ctx, earlierCodexLaunches)
	// Failed and dropped restores publish nothing themselves; tell event
	// followers how every agent they saw as "restoring" turned out. After
	// MarkReady, so a snapshot taken once these events arrive already reports
	// the post-ready status; nothing between RestoreAgents and here returns.
	publishRestoreOutcomes(homePath, restoring, supervisor.EphemeralAgents(), obs.Publisher)
	timer.Total()
	// After restore, so every drained agent is back (or knowably gone)
	// before it is told to resume; the daemon owns this step, so it runs
	// even if the CLI that restarted it died.
	startPendingResume(ctx, srv, supervisor, bridgeHub, homePath)
	// Best-effort and off the startup path: each fenced agent asks its
	// destination over ssh how its move ended.
	if moveMover != nil {
		go moveMover.ReconcilePending(ctx, drainLogf)
	}

	// opencode has no per-invocation system-prompt flag, so Leo's nudge is
	// delivered via opencode's global AGENTS.md instead. Only touch that
	// file (which lives outside any leo-managed directory) when opencode is
	// actually configured somewhere in this config.
	if cfg, err := config.Load(configPath); err == nil && cfg.UsesHarness("opencode") {
		if err := leomcp.EnsureOpenCodeContext(cfg); err != nil {
			fmt.Fprintf(os.Stderr, "warning: opencode global AGENTS.md refresh failed: %v\n", err)
		}
	}

	// Block until shutdown is signalled. Ephemeral agents (restored above or
	// spawned later via SpawnAgent) run their own goroutines against ctx and
	// clean themselves up on cancellation, so this call simply blocks until
	// shutdown.
	<-ctx.Done()
	return nil
}

// wireObservability builds the observability event bus, run log, and
// activity tracker, wires the run log as the Publisher for the supervisor,
// and starts the tracker's sweep loop in a goroutine tied to ctx (so it
// exits at shutdown rather than leaking). Extracted from
// defaultSupervisedExec so this wiring — the thing most likely to silently
// regress (an Option never passed, a goroutine never started) — is directly
// callable from a test without booting the whole daemon. presenceHeld (nil:
// never) holds iOS push while true; see wirePush.
//
// internal/run's producers are NOT wired here: every task execution is a
// `leo run` subprocess, a different OS process from the daemon, so a
// run.SetPublisher call made in this process could never be observed by
// run.publishEvent in that one. That producer instead reports over the IPC
// socket via daemon.ObservePublisher, wired per-invocation in
// internal/cli/run.go — see handleObserveTaskRun in internal/daemon/server.go
// for the daemon-side end of that path.
func wireObservability(ctx context.Context, sv *Supervisor, tmuxPath string, presenceHeld func() bool) observability {
	// runLog forwards every event to bus (the HTTP layer's read seam) and
	// additionally records task runs, so it is the single Publisher the
	// supervisor is given — see internal/observe.RunLog's doc comment for why
	// it wraps the bus rather than subscribing to it.
	bus := observe.NewBus()
	runLog := observe.NewRunLog(bus, 0)
	// messageLog wraps runLog for the same reason runLog wraps bus: recording
	// must be synchronous with publish, since a dropped subscriber would make
	// the snapshot's recent_messages silently incomplete. The web layer
	// publishes agent-to-agent messages through it; the supervisor keeps
	// publishing through runLog, which no message event ever reaches.
	messageLog := observe.NewMessageLog(runLog, 0)
	// pub is runLog, plus push notifications to paired phones when the
	// daemon has a home: the supervisor and the attention store publish
	// through it, so it sees every attention transition and agent stop.
	var pub observe.Publisher = runLog
	if sv.homePath != "" {
		var allow func(agent, state string) bool
		if sv.configPath != "" {
			configPath := sv.configPath
			allow = newPushPolicy(func() (*config.Config, error) { return config.Load(configPath) }, sv.homePath)
		}
		pub = wirePush(ctx, runLog, filepath.Join(sv.homePath, "state"), allow, presenceHeld)
	}
	sv.SetPublisher(pub)

	// attention publishes through pub like every other agent event. The
	// tracker copies it onto sweep events; the store reads the tracker's
	// reading back for its own events, hence the post-construction setter.
	attention := observe.NewAttentionStore(pub)
	if sv.homePath != "" {
		// At-rest attention survives a daemon restart (see Restore).
		attention.EnablePersistence(ctx, attentionFilePath(sv.homePath), func(format string, args ...any) {
			fmt.Fprintf(os.Stderr, format+"\n", args...)
		})
	}
	sv.SetAttention(attention)
	progress := observe.NewProgressStore(nil, pub)
	sv.SetProgress(progress)
	autoCmds := observe.NewAutoCommands(nil, progress, attention.AgentForToken)
	sv.SetAutoCommands(autoCmds)

	// sv.SessionNames is the narrow accessor onto the live agent-name ->
	// tmux-session-name mapping the tracker sweeps (see its doc comment for
	// why it isn't recomputed here).
	tracker := observe.NewTracker(tmuxPath, sv.SessionNames, runLog, observe.WithAttention(attention))
	attention.SetActivityProvider(tracker)
	go tracker.Start(ctx)

	return observability{Bus: bus, RunLog: runLog, MessageLog: messageLog, Tracker: tracker, Attention: attention, Progress: progress, AutoCommands: autoCmds, Publisher: pub}
}

// clientToolCeilingMargin is how far under the harness's tool-call ceiling
// (leomcp.ToolTimeout) a parked client-tool call gives up, so leo reports the
// timeout itself rather than the harness killing the call unannounced.
const clientToolCeilingMargin = time.Minute

// newClientToolsRelay builds the client-tools relay. Its ever-registered flag
// and tool names persist at <home>/state/client-tools.json; events go out on
// the observability bus.
func newClientToolsRelay(homePath string, pub observe.Publisher) *clienttools.Relay {
	flag := clienttools.NewEverRegistered(
		clienttools.NewFileFlagStore(filepath.Join(homePath, "state", leotools.ClientToolsStateFile)),
		func(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) },
	)
	return clienttools.NewRelay(clienttools.RelayOptions{
		Registry: clienttools.RegistryOptions{IsBuiltin: leotools.IsKnownTool},
		Calls:    clienttools.CallsOptions{MaxWait: leomcp.ToolTimeout - clientToolCeilingMargin},
		Flag:     flag,
		Publish:  pub,
	})
}

// openChat opens Leo Chat's store at <home>/state/chat.db and names its
// attachment directory. A store that cannot open leaves chat off rather
// than the daemon down.
func openChat(homePath string) (*chat.Store, string) {
	if homePath == "" {
		return nil, ""
	}
	state := filepath.Join(homePath, "state")
	store, err := chat.OpenStore(filepath.Join(state, "chat.db"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: Leo Chat disabled: %v\n", err)
		return nil, ""
	}
	return store, filepath.Join(state, "chat", "attachments")
}

// openSidebarLayout opens the sidebar sections store under homePath,
// publishing changes through pub. A store that cannot open leaves the feature
// off (its routes answer 503) rather than the daemon down.
func openSidebarLayout(homePath string, pub observe.Publisher) *sidebarlayout.Store {
	if homePath == "" {
		return nil
	}
	store, err := sidebarlayout.Open(homePath, pub)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: sidebar layout disabled: %v\n", err)
		return nil
	}
	return store
}

// wireDaemon hands the observability pieces to the daemon server. Must run
// before srv.StartWeb, which threads them into the web server.
func (o observability) wireDaemon(srv *daemon.Server, version string) {
	srv.SetObservability(o.Bus, o.RunLog, o.MessageLog, o.Tracker, version)
	srv.SetAttention(o.Attention)
	srv.SetProgress(o.Progress)
	srv.SetAutoCommands(o.AutoCommands)
	if o.Chat != nil {
		srv.SetChat(o.Chat, o.ChatAttachments, o.Publisher)
	}
	if o.Sidebar != nil {
		srv.SetSidebarLayout(o.Sidebar)
	}
}

// wireManager hands the observability pieces to the agent manager. RunLog is
// the same Publisher wired into the supervisor — see
// agent.Manager.SetPublisher's doc comment for why the manager needs its own
// seam: a stop/rename against a non-live agent never reaches
// sup.StopAgent/RenameAgent, so it never reaches the supervisor's own
// publish calls either.
func (o observability) wireManager(m *agent.Manager, cfgLoader func() (*config.Config, error)) {
	m.SetPublisher(o.RunLog)
	m.SetAttention(o.Attention)
	m.SetProgress(o.Progress)
	if o.Sidebar != nil {
		// A deleted agent leaves its sidebar section; a renamed one keeps it.
		m.SetNameObserver(sidebarObserver(o.Sidebar))
		// A new agent a section rule matches is filed once, at creation.
		m.SetCreateObserver(sectionPlacer(o.Sidebar, cfgLoader))
	}
}

// sectionPlacer files newly created agents into sidebar sections by
// appearance_rules, logging a failed placement.
func sectionPlacer(store *sidebarlayout.Store, cfgLoader func() (*config.Config, error)) agent.SectionPlacer {
	return agent.SectionPlacer{Store: store, Config: cfgLoader, Logf: func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "warning: "+format+"\n", args...)
	}}
}

// sidebarObserver prunes and renames agents in the sidebar layout, logging a
// failed write.
func sidebarObserver(store *sidebarlayout.Store) sidebarlayout.Observer {
	return sidebarlayout.Observer{Store: store, Logf: func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "warning: "+format+"\n", args...)
	}}
}

// observability bundles what wireObservability builds for daemon boot.
type observability struct {
	Bus        *observe.Bus
	RunLog     *observe.RunLog
	MessageLog *observe.MessageLog
	Tracker    *observe.Tracker
	Attention  *observe.AttentionStore
	Progress   *observe.ProgressStore
	// AutoCommands turns agents' hooks into automatic command tasks.
	AutoCommands *observe.AutoCommands
	// Publisher is the full publish chain (push-wrapped when the daemon has
	// a home), which Leo Chat events go through so chat messages push.
	Publisher observe.Publisher
	// Chat is Leo Chat's store (nil: chat off) and ChatAttachments its
	// attachment directory; set by openChat.
	Chat            *chat.Store
	ChatAttachments string
	// Sidebar is the sidebar sections store (nil: feature off); set by
	// openSidebarLayout.
	Sidebar *sidebarlayout.Store
}

// driverFor resolves a spec's session driver. Empty harness means claude
// (records/state written before the field existed).
func driverFor(harnessName string) harness.SessionDriver {
	if harnessName == "" {
		harnessName = "claude"
	}
	h, err := harness.Get(harnessName)
	if err != nil {
		return nil // unreachable for validated configs; callers nil-check
	}
	return h.Driver()
}

// handleForSpec builds the SessionHandle superviseProcess hands to drivers.
func handleForSpec(spec ProcessSpec, id *procIdentity, homePath, tmuxPath string) harness.SessionHandle {
	kind := spec.Kind
	if kind == "" {
		kind = harness.KindAgent
	}
	return harness.SessionHandle{
		Kind:          kind,
		Name:          id.Name(),
		TmuxSession:   id.SessionName(),
		Workspace:     spec.WorkDir,
		HomePath:      homePath,
		Env:           spec.Env,
		TmuxPath:      tmuxPath,
		OpeningPrompt: spec.OpeningPrompt,
		IDs:           agentOrProcessIDs(homePath, id.Name()),
	}
}

// superviseProcess runs a single process in a tmux session with restart loop.
// Every registered harness (claude, codex, opencode) is DriveTmux today — a
// resident TUI supervised in a leo tmux session — so this loop is the single
// supervise path for every spec regardless of harness. Harness-specific
// behavior (workspace trust, resume-argv rewriting, dialog dismissal,
// quick-exit recovery) is expressed entirely through the driver's optional
// capability interfaces (PreLauncher, SessionArgsRefresher, PaneCare,
// QuickExitRecovery), asserted below; claude's driver leaves the
// PreLaunch/RefreshArgs hooks nil, so both no-op — it does use
// PaneCare/QuickExitRecovery.
func superviseProcess(ctx context.Context, tmuxPath, claudePath string, spec ProcessSpec, homePath string, sv *Supervisor, id *procIdentity) {
	sv.initState(spec.Name)
	defer sv.leaveCodex(id)

	// Resolve the driver once per supervise loop. Error is impossible for the
	// compiled-in claude adapter; on the defensive path drv stays nil and every
	// type assertion below (PaneCare, QuickExitRecovery, PreLauncher,
	// SessionArgsRefresher) simply misses, which degrades to "skip
	// dismissal" / "default quick-exit clear" / "no pre-launch hook" / "argv
	// unchanged" — the historical pre-driver behavior minus dialog
	// auto-dismissal.
	drv := driverFor(spec.Harness)

	harnessName := spec.Harness
	if harnessName == "" {
		harnessName = "claude"
	}
	binPath := harnessBinaryPath(harnessName, claudePath)

	var paneKey func(string) string
	if care, ok := drv.(harness.PaneCare); ok {
		paneKey = care.PaneKey
	}

	backoff := initialBackoff
	// adopt is a one-shot: honored only on the first iteration, and only when
	// the session actually survived the daemon bounce. Any in-loop restart
	// below always spawns a fresh session.
	adopt := spec.Adopt
	// openingPrompt is one-shot across restart iterations: delivered by the
	// driver's Start on the first successful launch (create or adopt), then
	// cleared so an in-loop restart never replays it.
	openingPrompt := spec.OpeningPrompt
	// forceLegacy turns the bridge off for the rest of this loop once a
	// bridged launch failed it: its mod did not connect in time, it refused
	// the opening (see watchBridgeLaunch), or the launch ended before its mod
	// ever connected — a claude that cannot load the mod must not crash-loop
	// with it.
	forceLegacy := false
	// opening tracks the claude opening brief across launches: delivered
	// over the bridge only once the mod acks it (see openingDelivery).
	opening := newOpeningDelivery(homePath, spec, id)
	// envFresh: spec.Env's secret values were resolved by the caller for this
	// spawn's first launch. Every other launch resolves them again.
	envFresh := !spec.Adopt

	for {
		// Snapshot identity for this iteration. The tmux session name is also
		// re-read live by waitForSessionEnd (via id) so a rename mid-wait is
		// absorbed; the snapshot here governs this iteration's kill/new-session
		// and name-keyed state files.
		name := id.Name()
		sessionName := id.SessionName()
		currentArgs := id.Args()

		sv.setState(name, id, "running")

		// Clear any prior exit.code so a shell SIGKILL mid-run doesn't leave
		// the previous iteration's code on disk to be misattributed here.
		if spec.StateDir != "" {
			resetExitCode(spec.StateDir, name)
		}

		doAdopt := adopt && tmuxHasSession(tmuxPath, sessionName)
		adopt = false

		// Per-launch bridge state: the plan, the context its watchers run
		// under (ended once this launch's session is over), and whether the
		// mod failed to connect so the launch must be redone legacy-style.
		var (
			bl        bridgeLaunch
			fellBack  atomic.Bool
			launchCtx context.Context
			endLaunch context.CancelFunc
			// settleArgvOpening finishes watching the transcript for an
			// opening this launch carried on argv; see watchTranscript.
			settleArgvOpening = func() {}
			// settleMail waits out a legacy launch's paste of the messages
			// earlier launches left undelivered; see pasteMail.
			settleMail = func() {}
			// codexRun is this launch's app-server side; nil without one.
			codexRun *codexRun
		)

		startTime := time.Now()
		if doAdopt {
			// Re-attach to the session that outlived the previous daemon
			// instead of recreating it. The running claude keeps its
			// conversation and in-flight work untouched — a daemon restart
			// (`leo update`, `leo service restart`) becomes a no-op for the
			// agent. If this session later ends, the loop falls through to a
			// normal fresh spawn (adopt is already cleared).
			var err error
			primaryPane, err := tmuxPrimaryPane(tmuxPath, sessionName)
			if err != nil {
				// Keep the adopted agent running when a transient tmux failure
				// prevents legacy-pane recovery. The poll retries recovery; a
				// failed probe must not turn a healthy adopted session into a
				// restart loop.
				fmt.Fprintf(os.Stderr, "[%s] warning: tmux primary-pane adoption: %v\n", name, err)
			} else {
				spec.primaryPane = primaryPane
			}
			fmt.Fprintf(os.Stdout, "[%s] adopted existing tmux session '%s', claude already running\n", name, sessionName)
			// The surviving claude's mod reconnects under the key and launch
			// token it was launched with, which only its session
			// environment still knows.
			if key, launch, ok := tmuxSessionBridge(tmuxPath, sessionName); ok && harnessName == "claude" {
				// The previous daemon may have gone before the mod acked
				// the opening its launch queued, or messages queued for
				// the agent. Queued again under their ids, each either runs
				// now or, if it already ran, is only re-acked.
				bl = sv.adoptBridge(id, key, launch, conversationArg(currentArgs), opening)
			} else {
				id.setLegacy()
				sv.ReleaseAdoption(name)
			}
			codexRun = sv.adoptCodexLaunch(tmuxPath, sessionName, id)
			launchCtx, endLaunch = context.WithCancel(ctx)
			if bl.bridged {
				go sv.watchBridgeLaunch(launchCtx, id, bl, opening, tmuxPath, &fellBack)
			} else {
				// A legacy session the previous daemon launched carried its
				// opening on argv; that daemon may have died before it saw
				// the opening run.
				settleArgvOpening = opening.watchTranscript(launchCtx, spec.WorkDir, conversationArg(currentArgs))
				settleMail = sv.pasteMail(launchCtx, id, tmuxPath, nil)
			}
			// Working and unknown attention do not survive a daemon restart:
			// an agent launched with hooks is unknown until its next hook
			// fires, which carries the token persisted at launch. At-rest
			// attention (finished, needs_input, errored) of that same launch
			// is restored first; launchAttention then leaves it be.
			if token := storedAttentionToken(homePath, name); token != "" {
				spec.attentionToken = token
				sv.registerAttentionToken(name, id, token)
				sv.restoreAttention(name, id, token)
				sv.launchAttention(name, id, observe.AttentionUnknown)
			} else {
				spec.attentionToken = ""
			}
		} else {
			// Every fresh launch looks claude up afresh: a crash-restart after
			// claude moved, was uninstalled or was installed since spawn.
			if sv.claudeLookup != nil && harnessName == "claude" {
				path, err := sv.claudeLookup()
				if err != nil {
					sv.setState(name, id, "restarting")
					fmt.Fprintf(os.Stderr, "[%s] %v, retrying in %s\n", name, err, backoff)
					select {
					case <-ctx.Done():
						sv.setState(name, id, "stopped")
						return
					case <-time.After(backoff):
					}
					backoff = time.Duration(math.Min(float64(backoff)*2, float64(maxBackoff)))
					continue
				}
				binPath = path
			}
			if !envFresh && len(spec.EnvSecrets) > 0 {
				// A launch never goes ahead without its secrets: a failure
				// waits and retries, naming the reference, as a missing
				// claude does above.
				env, err := agent.HydrateEnv(agentstore.Record{Env: spec.Env, EnvSecrets: spec.EnvSecrets}, sv.secretEnv)
				if err != nil {
					sv.setState(name, id, "restarting")
					fmt.Fprintf(os.Stderr, "[%s] %v, retrying in %s\n", name, err, backoff)
					select {
					case <-ctx.Done():
						sv.setState(name, id, "stopped")
						return
					case <-time.After(backoff):
					}
					backoff = time.Duration(math.Min(float64(backoff)*2, float64(maxBackoff)))
					continue
				}
				spec.Env = env
			}
			envFresh = false
			if pl, ok := drv.(harness.PreLauncher); ok {
				if err := pl.PreLaunch(handleForSpec(spec, id, homePath, tmuxPath)); err != nil {
					fmt.Fprintf(os.Stderr, "[%s] pre-launch: %v\n", name, err)
				}
			}
			if rf, ok := drv.(harness.SessionArgsRefresher); ok {
				currentArgs = rf.RefreshSessionArgs(currentArgs, agentOrProcessIDs(homePath, name).Get())
				id.setArgs(currentArgs)
			}

			// launchArgs carries this launch's attention hooks; currentArgs
			// (and the stored args behind it) never do.
			spec.brief = sv.briefEnabled()
			if homePath != "" {
				spec.socketPath = daemon.SockPath(homePath)
			}
			launchHandle := handleForSpec(spec, id, homePath, tmuxPath)
			launchHandle.ApproveDeniedActions = sv.approveDeniedActions()
			launchArgs, hooked := attentionLaunchArgs(drv, launchHandle, currentArgs, spec, name, sv.reportCmdOrDefault())
			spec.attentionToken = ""
			if hooked {
				if token, ok := launchAttentionToken(homePath, name); ok {
					spec.attentionToken = token
					sv.registerAttentionToken(name, id, token)
				} else {
					launchArgs, hooked = currentArgs, false
				}
			}
			if !hooked && spec.Kind == harness.KindAgent {
				_ = persistAttentionToken(homePath, name, "")
			}
			// A session restored to be adopted is gone: what it reserved is
			// this launch's to take, or anyone's.
			sv.ReleaseAdoption(name)
			// The opening is queued before the session exists, so nothing
			// sent to the new claude can overtake it.
			conversation := conversationArg(currentArgs)
			bl = sv.planBridgeLaunch(ctx, binPath, harnessName, id, forceLegacy, conversation)
			if bl.bridged && opening.bridgeable(conversation) {
				bl, _ = sv.queueOpening(id, bl, opening)
			}
			// What earlier launches left undelivered queues behind the
			// opening, before the mod can connect and anyone route to it.
			if bl.bridged {
				bl.carried = sv.carryMail(sv.bridgeWiring().hub, id, bl.target)
			}
			var launchCfg *config.Config
			if bl.bridged {
				launchCfg = sv.launchConfig(id.Name())
			}
			launchArgs, launchSpec, pasteBrief := bridgeLaunchSpec(bl, launchArgs, spec, opening.has(conversation), launchCfg)
			paneBin, paneArgs := binPath, launchArgs
			codexRun = sv.planCodexLaunch(id, spec.WorkDir, launchArgs)
			if codexRun != nil {
				launchSpec.codexSocket = codexRun.launch.Socket()
				paneBin, paneArgs = codexHostCommand(sv.reportCmdOrDefault()[0], codexRun.launch, spec.WorkDir, binPath, launchArgs)
			}
			claudeCmd := buildClaudeShellCmd(paneBin, paneArgs, launchSpec, os.Getenv("PATH"))
			// Env rides as `-e KEY=VALUE` argv, never inside claudeCmd: tmux
			// persists a pane's start command, so an interpolated credential
			// stays readable for the life of the session. See sessionEnvArgs.
			envArgs := sessionEnvArgs(tmuxPath, launchSpec, os.Stderr)

			// Kill any stale tmux session with our name
			exec.Command(tmuxPath, tmux.Args("kill-session", "-t", tmux.Target(sessionName))...).Run()

			// Create a detached tmux session running claude
			newSessionArgs := []string{
				"new-session", "-d", "-P", "-F", "#{pane_id}", "-s", sessionName,
				"-c", spec.WorkDir,
				"-x", "200", "-y", "50",
			}
			newSessionArgs = append(newSessionArgs, envArgs...)
			newSessionArgs = append(newSessionArgs, claudeCmd)
			createCmd := exec.CommandContext(ctx, tmuxPath, tmux.Args(newSessionArgs...)...)
			createCmd.Dir = spec.WorkDir
			createCmd.Env = os.Environ()
			// Surface tmux's own diagnostics. Without this a spawn failure
			// logs only "exit status 1" on every backoff — which is exactly
			// what an unsupported `-e` on tmux < 3.2 looks like. The argv
			// carries credentials; tmux's stderr does not.
			createCmd.Stderr = os.Stderr

			out, err := createCmd.Output()
			if err != nil {
				sv.endCodexLaunch(id)
				sv.endBridgedLaunch(bl, opening)
				sv.endLaunchToken(homePath, name, spec.attentionToken)
				sv.setState(name, id, "restarting")
				fmt.Fprintf(os.Stderr, "[%s] tmux new-session failed: %v, retrying in %s\n", name, err, backoff)
				select {
				case <-ctx.Done():
					sv.setState(name, id, "stopped")
					return
				case <-time.After(backoff):
				}
				backoff = time.Duration(math.Min(float64(backoff)*2, float64(maxBackoff)))
				continue
			}
			primaryPane := strings.TrimSpace(string(out))
			if err := setTmuxPrimaryPane(tmuxPath, sessionName, primaryPane); err != nil {
				killSession(tmuxPath, sessionName, name)
				sv.endCodexLaunch(id)
				sv.endBridgedLaunch(bl, opening)
				sv.endLaunchToken(homePath, name, spec.attentionToken)
				sv.setState(name, id, "restarting")
				fmt.Fprintf(os.Stderr, "[%s] tmux primary-pane setup failed: %v, retrying in %s\n", name, err, backoff)
				select {
				case <-ctx.Done():
					sv.setState(name, id, "stopped")
					return
				case <-time.After(backoff):
				}
				backoff = time.Duration(math.Min(float64(backoff)*2, float64(maxBackoff)))
				continue
			}
			spec.primaryPane = primaryPane

			fmt.Fprintf(os.Stdout, "[%s] tmux session '%s' created, claude running\n", name, sessionName)
			launchCtx, endLaunch = context.WithCancel(ctx)
			if bl.bridged {
				go sv.watchBridgeLaunch(launchCtx, id, bl, opening, tmuxPath, &fellBack)
			}
			var pasteOpening func()
			switch {
			case pasteBrief != "":
				pasteOpening = func() { pasteOversizedOpening(launchCtx, tmuxPath, id, pasteBrief, opening, conversation) }
			case launchSpec.OpeningBriefPath != "":
				settleArgvOpening = opening.watchTranscript(launchCtx, spec.WorkDir, conversation)
			}
			switch {
			case !bl.bridged:
				// Without the bridge, what earlier launches left undelivered
				// is pasted, after the opening.
				settleMail = sv.pasteMail(launchCtx, id, tmuxPath, pasteOpening)
			case pasteOpening != nil:
				go pasteOpening()
			}
			if spec.Kind == harness.KindAgent {
				if hooked {
					// Every launch, resumed or not, knows nothing until a hook
					// fires; only hooks set working. Already-tracked attention
					// (the spawn preset, an early hook, a restart's errored)
					// is kept.
					sv.launchAttention(name, id, observe.AttentionUnknown)
				} else {
					sv.dropAttention(name, id)
				}
			}

			// If any --dangerously-load-development-channels flags are present,
			// claude will show an interactive confirmation prompt on a fresh
			// start. Dismiss it by sending Enter (the default-highlighted
			// option is "I am using this for local development"). Runs in a
			// goroutine so the restart loop isn't blocked if the prompt never
			// appears. Skipped for an adopted session — that claude is already
			// running past the prompt.
			if hasDevChannelFlag(currentArgs) {
				fmt.Fprintf(os.Stdout, "[%s] auto-accepting dev-channel prompt\n", name)
				go func(sess string) {
					if err := tmux.AcceptDevChannelPrompt(ctx, tmuxPath, sess); err != nil && ctx.Err() == nil {
						fmt.Fprintf(os.Stderr, "[%s] warning: dev-channel auto-accept failed: %v\n", name, err)
					}
				}(sessionName)
			}
		}

		// Give the driver a chance to do whatever it needs before the first
		// Inject (e.g. delivering an opening prompt). Runs in a goroutine so
		// a slow/blocked Start never stalls the restart loop; claude's Start
		// is a no-op so this is behavior-neutral for every existing config.
		// The opening prompt is one-shot: cleared after the first launch
		// (create or adopt) so an in-loop restart never replays it.
		if drv != nil {
			startHandle := handleForSpec(spec, id, homePath, tmuxPath)
			startHandle.OpeningPrompt = openingPrompt
			openingPrompt = ""
			start := drv.Start
			if id.codex != nil {
				start = func(ctx context.Context, h harness.SessionHandle) error { return sv.startCodex(ctx, id, drv, h) }
			}
			sv.starts.Go(func() {
				if err := start(ctx, startHandle); err != nil && ctx.Err() == nil {
					fmt.Fprintf(os.Stderr, "[%s] driver start: %v\n", startHandle.Name, err)
				}
			})
		}
		// After the opening is on its way: a settled session means it was.
		if codexRun != nil {
			codexRun.start()
		}

		ended := waitForSessionEnd(ctx, tmuxPath, id, spec, startTime, paneKey)
		endLaunch()
		// This launch is over for this daemon either way; its late hooks
		// must go nowhere. The stored token stays on a shutdown (the
		// session survives for adopt); StopAgent clears it on a stop.
		sv.attentionStore().UnregisterToken(spec.attentionToken)
		if ended {
			sv.setState(name, id, "stopped")
			return
		}

		elapsed := time.Since(startTime)

		// Check if we were signaled to stop
		select {
		case <-ctx.Done():
			sv.setState(name, id, "stopped")
			return
		default:
		}

		// The launch is over: what it delivered is settled before the next
		// launch decides what to deliver, and nothing it left queued may
		// reach the next one but by the outbox.
		settleArgvOpening()
		settleMail()
		sv.endCodexLaunch(id)
		bridgeConnected := sv.endBridgedLaunch(bl, opening)

		// The bridged launch's mod never connected (or refused the opening),
		// so its opening prompt never ran and nothing else has: relaunch at
		// once the legacy way, the opening back on argv. Not a crash: no
		// restart is counted and no backoff is served.
		if fellBack.Load() {
			sv.endLaunchToken(homePath, id.Name(), spec.attentionToken)
			sv.clearProgress(id.Name(), id)
			forceLegacy = true
			currentArgs = argsAfterBridgeFallback(currentArgs, spec.Env, spec.WorkDir)
			id.setArgs(currentArgs)
			fmt.Fprintf(os.Stderr, "[%s] relaunching without the leo bridge\n", name)
			continue
		}

		// Neither ctx nor a stop asked for this exit: the harness died on
		// its own. One that died before its mod ever connected may be
		// choking on the mod itself; it must not crash-loop with it.
		if bl.bridged && !bridgeConnected && !forceLegacy {
			forceLegacy = true
			fmt.Fprintf(os.Stderr, "[%s] claude exited before its leo bridge connected; relaunching without the bridge\n", name)
		}
		sv.endLaunchToken(homePath, id.Name(), spec.attentionToken)
		sv.clearProgress(id.Name(), id)
		sv.markAttention(name, id, observe.AttentionErrored)
		sv.setState(name, id, "restarting")
		sv.incrementRestarts(name, id)

		// A very-quick exit means this iteration's session-selection flag is
		// unusable. Degrade in two steps so we recover the conversation when
		// we can and only fall back to a fresh session when resuming itself
		// fails:
		//
		//   1. --session-id <id> → --resume <id>
		//      claude refuses `--session-id` when that id's jsonl already
		//      exists ("Session ID ... is already in use") — which happens
		//      whenever we re-spawn a session whose transcript was already
		//      written (e.g. the tmux session was killed out from under us).
		//      Resuming rehydrates the existing conversation instead of
		//      crash-looping on a taken id.
		//   2. --resume <id> → fresh
		//      Resume itself quick-exited, so treat the jsonl as poisoned:
		//      strip it, clear the stored session, and mark the agent
		//      NoResume so a daemon restart won't reintroduce --resume via
		//      RestoreAgents. No-op for non-agent specs (no matching record).
		if elapsed < quickExitThreshold {
			newArgs, action := recoverQuickExit(drv, currentArgs)
			switch action {
			case harness.QuickExitRetryArgs:
				currentArgs = newArgs
				id.setArgs(currentArgs)
				fmt.Fprintf(os.Stderr, "[%s] %s exited quickly (%.0fs), retrying with --resume\n", name, harnessName, elapsed.Seconds())
			case harness.QuickExitClearAndNoResume:
				currentArgs = newArgs
				id.setArgs(currentArgs)
				clearProcessSession(homePath, name)
				markAgentNoResume(homePath, name)
				fmt.Fprintf(os.Stderr, "[%s] %s exited quickly (%.0fs), cleared stale session\n", name, harnessName, elapsed.Seconds())
			case harness.QuickExitClearSession:
				clearProcessSession(homePath, name)
				fmt.Fprintf(os.Stderr, "[%s] %s exited quickly (%.0fs)\n", name, harnessName, elapsed.Seconds())
			case harness.QuickExitNone:
				fmt.Fprintf(os.Stderr, "[%s] %s exited quickly (%.0fs)\n", name, harnessName, elapsed.Seconds())
			}
		}

		// Read exit info written by the shell wrapper, compose the per-process
		// post-mortem, and emit the new log line. All of this is best-effort —
		// when StateDir is empty or the shell didn't finish writing (e.g.
		// SIGKILL to tmux), we still log what we can.
		exitCode, codeOK := 0, false
		signal := "none"
		var tail []string
		if spec.StateDir != "" {
			exitCode, codeOK = readExitCode(spec.StateDir, name)
			if codeOK {
				signal = decodeSignal(exitCode)
			}
			tail = tailLines(processStderrPath(spec.StateDir, name), exitStderrTailLines)
			_ = writeExitLog(spec.StateDir, name, exitCode, codeOK, signal, elapsed, tail)
		}
		logProcessExit(os.Stderr, name, elapsed, backoff, exitCode, codeOK, signal,
			processExitLogPath(spec.StateDir, name), len(tail) > 0)

		// Sleep the current backoff, then advance for the NEXT iteration.
		// `backoff` starts at initialBackoff on cold start; a run that lasts
		// >= healthyUptimeThreshold resets it, anything shorter doubles it
		// up to maxBackoff. The <15s quick-exit path above also strips
		// --resume but doesn't change backoff — it's purely a session fix.
		select {
		case <-ctx.Done():
			sv.setState(name, id, "stopped")
			return
		case <-time.After(backoff):
		}
		backoff = advanceBackoff(backoff, elapsed)
	}
}

// waitForSessionEnd blocks until the tmux session ends or the context is cancelled.
// Returns true if the context was cancelled (should stop).
//
// paneKey decides how to clear a blocking startup/announcement dialog seen in
// a captured pane (see harness.PaneCare). nil means the driver has no pane
// care to offer, so dismissal is skipped entirely.
//
// A cancelled context never kills the session, whatever cancelled it. Daemon
// shutdown (SIGTERM, graceful restart, handover bootout, kickstart -k) must
// leave every session running for the next daemon to adopt, and a per-agent
// cancel comes from stopAgentProcess, which already killed the session itself
// and may since have handed the name to a successor whose fresh session must
// not be touched. Only an explicit stop or delete kills a session.
func waitForSessionEnd(ctx context.Context, tmuxPath string, id *procIdentity, spec ProcessSpec, startTime time.Time, paneKey func(string) string) bool {
	_ = spec      // kept in signature for future lifecycle hooks
	_ = startTime // kept in signature for future lifecycle hooks
	for {
		select {
		case <-ctx.Done():
			return true
		case <-time.After(sessionPollInterval):
		}

		// Re-read the session name each poll so a live rename is followed
		// rather than reported as a vanished session.
		sessionName := id.SessionName()
		if !tmuxHasSession(tmuxPath, sessionName) {
			return false
		}
		if spec.primaryPane == "" {
			// A transient tmux error during adoption must not demote this
			// session back to session-level supervision. Retry legacy recovery
			// until the pane can be recorded; after that, never resolve again.
			if pane, err := tmuxPrimaryPane(tmuxPath, sessionName); err == nil {
				spec.primaryPane = pane
			}
		}
		if spec.primaryPane != "" && !tmuxPrimaryPaneAlive(tmuxPath, spec.primaryPane) {
			killSession(tmuxPath, sessionName, id.Name())
			return false
		}

		// Auto-dismiss the "Resume from summary" prompt that blocks
		// unattended sessions when they exceed the context threshold, plus any
		// other blocking startup/announcement dialog, per the driver's policy.
		if paneKey != nil {
			dismissStartupDialog(tmuxPath, sessionName, id.Name(), paneKey)
		}
	}
}

const tmuxPrimaryPaneOption = "@leo_primary_pane"

// tmuxPrimaryPane returns the pane recorded at session launch. Sessions from
// before that metadata existed are adopted once by resolving their original
// pane and persisting the result under the same option.
func tmuxPrimaryPane(tmuxPath, sessionName string) (string, error) {
	out, err := exec.Command(tmuxPath, tmux.Args("show-options", "-t", tmux.Target(sessionName)+":", "-v", tmuxPrimaryPaneOption)...).Output()
	if err == nil {
		if pane := strings.TrimSpace(string(out)); pane != "" {
			return pane, nil
		}
	}

	pane, resolveErr := tmuxOriginalPane(tmuxPath, sessionName)
	if resolveErr != nil {
		return "", fmt.Errorf("resolve primary pane: %w", resolveErr)
	}
	if err := setTmuxPrimaryPane(tmuxPath, sessionName, pane); err != nil {
		return "", err
	}
	return pane, nil
}

// tmuxOriginalPane finds the pane that belonged to the session's first window,
// rather than whichever pane happens to be visible in the selected window.
func tmuxOriginalPane(tmuxPath, sessionName string) (string, error) {
	out, err := exec.Command(tmuxPath, tmux.Args("list-panes", "-s", "-t", tmux.Target(sessionName)+":", "-F", "#{window_index}.#{pane_index} #{pane_id}")...).Output()
	if err != nil {
		return "", err
	}
	bestWindow, bestPane := math.MaxInt, math.MaxInt
	bestID := ""
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		coordinates := strings.Split(fields[0], ".")
		if len(coordinates) != 2 {
			continue
		}
		window, windowErr := strconv.Atoi(coordinates[0])
		pane, paneErr := strconv.Atoi(coordinates[1])
		if windowErr != nil || paneErr != nil || window > bestWindow || (window == bestWindow && pane >= bestPane) {
			continue
		}
		bestWindow, bestPane, bestID = window, pane, fields[1]
	}
	if bestID == "" {
		return "", fmt.Errorf("no panes found")
	}
	return bestID, nil
}

func setTmuxPrimaryPane(tmuxPath, sessionName, pane string) error {
	if _, err := tmux.LowestPaneID(pane + "\n"); err != nil {
		return fmt.Errorf("invalid primary pane %q: %w", pane, err)
	}
	if err := exec.Command(tmuxPath, tmux.Args("set-option", "-t", tmux.Target(sessionName)+":", tmuxPrimaryPaneOption, pane)...).Run(); err != nil {
		return fmt.Errorf("set primary pane: %w", err)
	}
	return nil
}

func tmuxPrimaryPaneAlive(tmuxPath, pane string) bool {
	out, err := exec.Command(tmuxPath, tmux.Args("display-message", "-p", "-t", pane, "#{pane_dead}")...).Output()
	return err == nil && strings.TrimSpace(string(out)) == "0"
}

// dismissStartupDialog captures the session's recent pane and clears a blocking
// startup/announcement dialog so message injection isn't stuck behind it. See
// paneKey (harness.PaneCare.PaneKey) for the policy. Best-effort: capture/send
// failures are ignored and retried on the next poll.
//
// Auto-dismissal exists only to unblock UNATTENDED sessions. Claude's
// interactive /mcp (and /model, /config, ...) menu renders the same
// confirm/cancel footer as a blocking startup dialog, so a session with an
// attached tmux client is left alone entirely — a human who opened that menu
// handles it themselves; leo must not slam it shut out from under them.
func dismissStartupDialog(tmuxPath, sessionName, processName string, paneKey func(string) string) {
	if tmuxHasAttachedClient(tmuxPath, sessionName) {
		return
	}
	target := tmux.ResolvePaneOrFallback(context.Background(), tmuxPath, sessionName)
	out, err := exec.Command(tmuxPath, tmux.Args("capture-pane", "-t", target, "-p", "-S", "-10")...).Output()
	if err != nil {
		return
	}
	key := paneKey(string(out))
	if key == "" {
		return
	}
	fmt.Fprintf(os.Stderr, "[%s] dismissing startup dialog with %s\n", processName, key)
	exec.Command(tmuxPath, tmux.Args("send-keys", "-t", target, key)...).Run() //nolint:errcheck
}

// recoverQuickExit consults the driver's ladder when it has one; the default
// mirrors the historical behavior (clear the stored session, keep args).
func recoverQuickExit(drv harness.SessionDriver, args []string) ([]string, harness.QuickExitAction) {
	if r, ok := drv.(harness.QuickExitRecovery); ok {
		return r.RecoverQuickExit(args)
	}
	return args, harness.QuickExitClearSession
}

// resolveDaemonTmux picks the tmux binary every daemon call uses: Client, the
// binary matching a running server's version. Start only matters when a new
// server is created, and a crash restart of the supervised server reuses
// Client, so every path cached as a string stays valid. A pending upgrade or
// a server version with no copy is logged once, never fatal.
func resolveDaemonTmux(managedPath string, logw io.Writer) (string, error) {
	res := resolveTmuxFn(tmux.ResolveOptions{ManagedPath: managedPath})
	if res.Client == "" {
		return "", res.Err
	}
	if res.Pending != "" {
		fmt.Fprintln(logw, res.Pending)
	}
	if res.Err != nil {
		fmt.Fprintf(logw, "error: %v\n", res.Err)
	}
	return res.Client, nil
}

// markAgentNoResume sets NoResume=true and clears SessionID on the agentstore
// record matching name. The flag tells RestoreAgents to skip --resume on the
// next daemon restart so a poisoned session jsonl isn't re-rehydrated. It's a
// no-op when no agent record exists for this name (i.e. the spec is a regular
// supervised process, not an ephemeral agent).
func markAgentNoResume(homePath, name string) {
	path := agentstore.FilePath(homePath)
	records, err := agentstore.Load(path)
	if err != nil || len(records) == 0 {
		return
	}
	rec, ok := records[name]
	if !ok {
		return
	}
	if rec.NoResume && rec.SessionID == "" {
		return
	}
	rec.NoResume = true
	rec.SessionID = ""
	if err := agentstore.Save(homePath, rec); err != nil {
		fmt.Fprintf(os.Stderr, "[%s] warning: could not mark agent no-resume: %v\n", name, err)
	}
}

// clearProcessSession removes a single process's stored session so the next launch starts fresh.
// Only affects the named process; other processes' sessions are preserved.
func clearProcessSession(homePath, processName string) {
	sessFile := filepath.Join(homePath, "state", "sessions.json")
	data, err := readFile(sessFile)
	if err != nil {
		return
	}
	var store map[string]json.RawMessage
	if json.Unmarshal(data, &store) != nil {
		return
	}
	delete(store, "process:"+processName)
	updated, err := json.Marshal(store)
	if err != nil {
		return
	}
	_ = writeFile(sessFile, updated, 0600)
}

// shellQuote wraps a string in single quotes with proper escaping.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

// supervisorEnvKeyPattern restricts env-var names to the POSIX subset.
// This mirrors config.envKeyPattern and exists as defense-in-depth for the
// shell-string assembly in buildClaudeShellCmd. Config.Validate() is the
// primary gate; this rejects anything that slips through.
var supervisorEnvKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// supervisorWebPortPattern restricts LEO_WEB_PORT to decimal digits so the
// value can be safely interpolated unquoted. Empty values are handled
// separately by the caller (export is omitted).
var supervisorWebPortPattern = regexp.MustCompile(`^[0-9]+$`)

// supervisorWebTokenPattern matches the exact shape web.EnsureAPIToken writes:
// 32 random bytes hex-encoded, i.e. 64 hex characters. Defense-in-depth so a
// malformed token can never introduce shell tokens; shellQuote already makes
// that impossible, but the pattern also catches accidental corruption
// upstream.
var supervisorWebTokenPattern = regexp.MustCompile(`^[A-Fa-f0-9]{64}$`)

// buildClaudeShellCmd assembles the shell command string that tmux runs
// to launch claude. Defense-in-depth: every interpolated env key is
// validated against supervisorEnvKeyPattern, and spec.WebPort is
// validated against supervisorWebPortPattern, before being embedded in
// the resulting shell string. Invalid entries are dropped and a warning
// is written to warnOut.
//
// Values are shell-quoted via shellQuote (single-quote safe), so they
// cannot introduce new shell tokens even if they contain metacharacters.
// harnessBinaryPath resolves the executable the supervise loop should exec
// for a spec's harness. Claude (and the empty value on pre-field records)
// keeps the supervisor's already-resolved claudePath. Any other registered
// harness resolves its own binary — absolute via LookPath when the daemon's
// PATH can find it (so the pane doesn't depend on PATH order), bare
// otherwise so the pane's exported PATH still gets a chance. An unregistered
// name falls back to claudePath: config validation rejects those long before
// a spec reaches the supervisor, and the pane failure is loud either way.
// resolveOpeningBriefPath is the one choke point every spawn path (fresh
// spawn, Start, Restart, Reset, and RestoreAgents' boot-time replay) passes
// through before an opening-prompt brief id becomes a path ProcessSpec will
// hand to buildClaudeShellCmd's unquoted $(cat ...) substitution. id may
// originate from a hand-authored SpawnRequest today, but agentstore.Record.
// OpeningBriefID round-trips through JSON on disk, so it is treated as
// untrusted regardless of source:
//
//  1. claudeharness.AgentBriefPathForID rejects anything not matching
//     ^[0-9a-f]{32}$ before it ever becomes a path — an ID is never
//     interpolated into a path expression directly.
//  2. claudeharness.VerifyAgentBriefFile then Lstats the derived path
//     (never following a symlink) and requires a regular file, mode 0600,
//     owned by the current process's uid — catching a symlink or a
//     tampered/mismatched-owner file planted at that exact location.
//
// Either failure refuses the spawn outright with a clear error, rather than
// silently dropping the prompt and launching without it: a caller (or an
// attacker with write access to agentstore.json) that supplied a bad id gets
// a loud failure, not an agent that quietly starts without the prompt it was
// told to carry. An empty id is not an error — most agents have no opening
// prompt at all.
func resolveOpeningBriefPath(homePath, agentName, id string) (string, error) {
	if id == "" {
		return "", nil
	}
	path, err := claudeharness.AgentBriefPathForID(homePath, id)
	if err != nil {
		return "", fmt.Errorf("[%s] opening-brief id: %w", agentName, err)
	}
	if err := claudeharness.VerifyAgentBriefFile(path); err != nil {
		return "", fmt.Errorf("[%s] opening-brief file failed safety check: %w", agentName, err)
	}
	return path, nil
}

func harnessBinaryPath(harnessName, claudePath string) string {
	if harnessName == "" || harnessName == "claude" {
		return claudePath
	}
	h, err := harness.Get(harnessName)
	if err != nil {
		return claudePath
	}
	if abs, err := exec.LookPath(h.Binary()); err == nil {
		return abs
	}
	return h.Binary()
}

// dispatchIdentityEnvKeys are the vars that make `leo dispatch report` act
// for a dispatch run. sessionEnvArgs blanks them for every supervised agent.
var dispatchIdentityEnvKeys = []string{"LEO_DISPATCH_ID", "LEO_CONFIG"}

// sessionEnvArgs returns the `-e KEY=VALUE` args for tmux new-session,
// carrying the process's own configured env plus leo's control vars.
//
// PATH is deliberately absent: tmux ignores `-e PATH=…` entirely (verified on
// tmux 3.6a, with and without a pre-existing server), so listing it here
// would assert a guarantee tmux does not honour. PATH is exported inline in
// the pane command instead — see buildClaudeShellCmd.
//
// Env travels as argv rather than as `export K=V;` inside the shell command
// on purpose. tmux keeps a pane's start command for the life of the session
// (`list-panes -F '#{pane_start_command}'`, and it shows in ps), so anything
// interpolated there is readable for hours by every process running as the
// same user — including a 1Password service-account token. As new-session
// argv the value is exposed only in the short-lived tmux client's own argv:
// hours of exposure become milliseconds.
//
// This is exposure reduction, not isolation: `tmux show-environment` still
// reports session env to anyone who can reach the socket, and leo.yaml is
// readable by every same-uid agent anyway. It removes the copy that leaks
// incidentally.
//
// Requires tmux 3.2+ (`-e` on new-session), matching leo's documented tmux
// baseline. Keys are validated; leo's own vars win on collision, preserving
// the precedence of the old export ordering.
func sessionEnvArgs(tmuxPath string, spec ProcessSpec, warnOut io.Writer) []string {
	env := make(map[string]string, len(spec.Env)+4)

	for k, v := range spec.Env {
		if !supervisorEnvKeyPattern.MatchString(k) {
			if warnOut != nil {
				fmt.Fprintf(warnOut, "[%s] warning: dropping invalid env key %q\n", spec.Name, k)
			}
			continue
		}
		if k == "PATH" {
			// tmux ignores session-env PATH, and leo's own inline export runs
			// after it would anyway — as it did before this change too, so a
			// configured PATH has never taken effect. Say so rather than
			// letting it look applied.
			if warnOut != nil {
				fmt.Fprintf(warnOut, "[%s] warning: ignoring configured PATH — leo exports the daemon's PATH into the session\n", spec.Name)
			}
			continue
		}
		env[k] = v
	}

	// A supervised agent is never a dispatch. tmux seeds a new session from
	// the server's global env, which is the daemon's own; a daemon launched
	// from a dispatch pane would otherwise hand that pane's identity to every
	// agent, whose `leo dispatch report` hooks then report into the caller's
	// run. Blank rather than omit: omission leaves the inherited value alone.
	for _, k := range dispatchIdentityEnvKeys {
		env[k] = ""
	}
	// The bridge variables are leo's: a bridged launch sets them, any other
	// launch blanks them, so neither config nor an inherited daemon env can
	// point a mod at some other agent's bridge.
	for _, k := range bridgeEnvKeys {
		env[k] = spec.bridgeEnv[k]
	}
	env["LEO_PROCESS_NAME"] = spec.Name
	env["LEO_TMUX_PATH"] = tmuxPath
	// Routes `leo dispatch report` hook calls to this agent's attention. Set
	// by leo (never inherited from spec.Env) so a hook cannot be pointed at
	// another agent's state by config.
	delete(env, "LEO_ATTENTION_TOKEN")
	if spec.attentionToken != "" {
		env["LEO_ATTENTION_TOKEN"] = spec.attentionToken
	}
	// Like the token, leo's alone: config cannot switch the tool on.
	delete(env, leomcp.EnvBrief)
	if spec.brief {
		env[leomcp.EnvBrief] = "1"
	}
	// The daemon socket is leo's alone, like the token: config cannot point a
	// relay at some other socket.
	delete(env, "LEO_SOCKET")
	if spec.socketPath != "" {
		env["LEO_SOCKET"] = spec.socketPath
	}
	delete(env, codexSocketEnv)
	if spec.codexSocket != "" {
		env[codexSocketEnv] = spec.codexSocket
	}
	if spec.WebPort != "" {
		if supervisorWebPortPattern.MatchString(spec.WebPort) {
			env["LEO_WEB_PORT"] = spec.WebPort
		} else if warnOut != nil {
			fmt.Fprintf(warnOut, "[%s] warning: dropping invalid LEO_WEB_PORT %q\n", spec.Name, spec.WebPort)
		}
	}
	if spec.WebToken != "" {
		if supervisorWebTokenPattern.MatchString(spec.WebToken) {
			env["LEO_API_TOKEN"] = spec.WebToken
		} else if warnOut != nil {
			// Do not echo the token itself; it is a secret even when malformed.
			fmt.Fprintf(warnOut, "[%s] warning: dropping malformed LEO_API_TOKEN\n", spec.Name)
		}
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	// Map iteration is randomized; sort so the args are stable across spawns.
	sort.Strings(keys)

	out := make([]string, 0, len(keys)*2)
	for _, k := range keys {
		out = append(out, "-e", k+"="+env[k])
	}
	return out
}

// buildClaudeShellCmd assembles the command tmux runs in the pane. It carries
// no env except PATH — see sessionEnvArgs for why the rest moved out, and the
// PATH export below for why that one stayed.
func buildClaudeShellCmd(claudePath string, args []string, spec ProcessSpec, pathEnv string) string {
	quoted := make([]string, 0, len(args)+2)
	quoted = append(quoted, shellQuote(claudePath))
	for _, arg := range args {
		// Every ClaudeArgs element is shell-quoted, with no exceptions —
		// whether it came from config, an --env override, or a persisted
		// agentstore record. The one piece of unquoted shell text this
		// command line ever carries is appended below, from the typed
		// OpeningBriefPath field, never from ClaudeArgs.
		quoted = append(quoted, shellQuote(arg))
	}
	if spec.OpeningBriefPath != "" {
		// Deliberately NOT passed through shellQuote: BriefArgvWord's own
		// quoting keeps the substituted content — and the path itself — safe,
		// and a further shellQuote pass would wrap the whole thing in single
		// quotes and disable the "$(...)" expansion entirely. Appended last,
		// after the ordinary argv (mirroring where a claude opening prompt
		// has always sat: the trailing positional).
		quoted = append(quoted, claudeharness.BriefArgvWord(spec.OpeningBriefPath))
	}
	cmd := strings.Join(quoted, " ")

	// Wrap claude with stderr capture + exit-code persistence so the
	// supervisor can produce a post-mortem after tmux exits. Must happen
	// before exports are prepended so the exit-code capture references
	// claude's exit status, not some earlier export.
	if spec.StateDir != "" && spec.Name != "" {
		stderrPath := processStderrPath(spec.StateDir, spec.Name)
		exitPath := processExitCodePath(spec.StateDir, spec.Name)
		cmd = fmt.Sprintf("%s 2> %s; ec=$?; echo \"$ec\" > %s",
			cmd, shellQuote(stderrPath), shellQuote(exitPath))
	}

	// PATH stays inline, unlike the rest of the env. tmux runs this command
	// through $SHELL -c, so the shell's rc files run first — zsh sources
	// ~/.zshenv even non-interactively — and a PATH set there overrides the
	// one the pane inherits from the new-session client. An inline export
	// runs after rc files and wins, which is how leo's PATH has always
	// reached agents. Keeping it here changes no security property: PATH is
	// not a credential, and it was never the thing leaking from
	// pane_start_command.
	if pathEnv != "" {
		cmd = fmt.Sprintf("export PATH=%s; %s", shellQuote(pathEnv), cmd)
	}

	return cmd
}

// hasDevChannelFlag reports whether the claude arg list contains
// --dangerously-load-development-channels, which triggers an interactive
// confirmation prompt at launch.
func hasDevChannelFlag(args []string) bool {
	for _, a := range args {
		if a == "--dangerously-load-development-channels" {
			return true
		}
	}
	return false
}

func defaultStartProcess(leoPath, configPath, workDir string, logFile *os.File) (int, error) {
	cmd := exec.Command(leoPath, "service", "--supervised", "--config", configPath)
	cmd.Dir = workDir
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	if err := cmd.Start(); err != nil {
		return 0, err
	}

	// Detach — don't wait for the child
	go cmd.Wait()

	return cmd.Process.Pid, nil
}

func defaultOpenLogFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
}

func readPid(path string) (int, error) {
	data, err := readFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(data)))
}

func isRunning(pid int) bool {
	proc, err := findProcess(pid)
	if err != nil {
		return false
	}
	return proc.Signal(syscall.Signal(0)) == nil
}
