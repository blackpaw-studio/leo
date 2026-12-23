// Package consult runs one-off headless "second opinion" subagents and
// returns their final text synchronously to the caller.
package consult

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/harness"
	claudeharness "github.com/blackpaw-studio/leo/internal/harness/claude"
	"github.com/blackpaw-studio/leo/internal/leomcp"
	"github.com/blackpaw-studio/leo/internal/redact"
	"github.com/blackpaw-studio/leo/internal/tmux"
)

// dispatchIDEnv names the variable every dispatched or consulted run
// carries, set to its dispatch id.
const dispatchIDEnv = "LEO_DISPATCH_ID"

const (
	// RunTimeout is the authoritative deadline for one consult. A consult is
	// a full agent run, so this is generous; it stays a hard cap only so a
	// wedged harness process can't hold one of concurrency slots forever.
	// Harness-side MCP tool ceilings are derived from it (leomcp.ToolTimeout)
	// so leo, not the coding agent, is what times a consult out.
	RunTimeout = 30 * time.Minute
)

// ValidationError reports a request/configuration problem that should be
// returned to API clients as a 4xx response rather than an execution failure.
type ValidationError struct{ Err error }

func (e *ValidationError) Error() string { return e.Err.Error() }
func (e *ValidationError) Unwrap() error { return e.Err }

func invalidf(format string, args ...any) error {
	return &ValidationError{Err: fmt.Errorf(format, args...)}
}

type Dispatcher struct {
	// Logf writes one daemon log line (audit lines for read grants); nil
	// writes to os.Stderr.
	Logf func(format string, args ...any)
	// pendingRunFiles holds ids whose private run files are written ahead of
	// the run being published as non-terminal (a headless continuation), so
	// the startup sweep keeps them. Guarded by mu.
	pendingRunFiles map[string]int
	// afterContinuationMCPWrite, when set, runs right after a continuation
	// writes its MCP file; tests use it to interleave a sweep.
	afterContinuationMCPWrite func()
	// trackLog receives the background tracker's one-line decisions (ids
	// and fixed reasons only); nil means the daemon log, os.Stderr.
	trackLog io.Writer
	// Env expands variables in environment values; the zero value reads the
	// daemon's own process environment.
	Env   config.Expander
	slots *slotLimiter
	// exempt is the unlimited limiter runs started under a live dispatch use
	// in place of slots, so every slot code path works unchanged for them.
	exempt *slotLimiter
	// nestMu makes a nested start's cap check and its registration atomic.
	nestMu             sync.Mutex
	recorder           Recorder
	ExecCommandContext func(ctx context.Context, name string, args ...string) *exec.Cmd
	ProcessCommand     func(ctx context.Context, name string, args ...string) *exec.Cmd
	GitCommand         func(name string, args ...string) *exec.Cmd
	WorktreeSuffix     func() string
	daemonCtx          context.Context
	// background counts the goroutines the dispatcher spawned (see spawn).
	background sync.WaitGroup
	mu         sync.Mutex
	runs       map[string]*runState
	onStart    func(Record) string
	onCollect  func(Record)
	// retentionSweptAt is when SweepRetention last read the records.
	retentionSweptAt   time.Time
	interactiveRuntime InteractiveRuntime
	now                func() time.Time
	waits              map[string]int
	serial             map[string]*serialLock
	placement          *ViewerPlacementCoordinator
	attachPlacements   *AttachPlacements
	listClients        func(context.Context, string) ([]tmux.Client, error)
	// listAllClients lists the tmux clients of every session in one call; the
	// live placement watch (see PollPlacement) reads it each tick.
	listAllClients func(context.Context) ([]tmux.SessionClient, error)
	// placementCfg is the config of the latest Start, for the placement
	// decisions a live move has to make again.
	placementCfg *config.Config
	// adoptTimeout bounds how long a run adopted across a restart may stay
	// quiet (see restart_adopt.go); zero means the config default.
	adoptTimeout time.Duration
	// rootPlacements holds the live placement watch's per-root-session state.
	rootPlacements map[string]*rootPlacement
	// watchMu keeps placement polls from overlapping.
	watchMu              sync.Mutex
	waitResolvedHook     func()
	waitDoneHook         func(string)
	beforeOpeningInject  func()
	afterOpeningInject   func()
	beforeSendInjectable func()
	// afterQueuedGrant runs in a queued follow-up's goroutine once its slot
	// is granted, before it takes the dispatcher lock; queuedSendExited runs
	// when that goroutine returns. Tests use them to land a cancel or steer
	// in the grant gap and to know the goroutine is gone.
	afterQueuedGrant func()
	queuedSendExited func()
	// beforeHeadlessStart runs in a headless invocation's goroutine after its
	// slot is granted, just before the process is started. Tests use it to
	// land a cancel between admission and launch.
	beforeHeadlessStart func()
	// worktreeReaper kills processes left running in a worktree that cleanup
	// is about to decide; nil leaves them.
	worktreeReaper WorktreeReaper
	// paneOpWait bounds how long a cancellation waits for its queued pane
	// kill (see defaultPaneOpWait).
	paneOpWait time.Duration
	// beforeCancelSettle runs after a cancellation's pane teardown, just
	// before it settles the run. Tests use it to land work in that gap.
	beforeCancelSettle   func()
	notificationDelivery NotificationDelivery
	closeFinishedViewer  func(Record, func(string) error) (Record, error)
	// LeoMCP is the leo binary headless dispatches launch as their leo MCP
	// server. The zero value runs the bare "leo" from PATH.
	LeoMCP leomcp.Server
	// AgentToken is the daemon's agent bearer token. Headless children get it
	// in their process environment (never argv) so their leo MCP server runs
	// in full mode; empty leaves children local-only.
	AgentToken string
	// liveUsage reads running interactive claude dispatches' transcripts.
	liveUsage liveUsageConfig
	// usageReader finds the reader of a harness whose interactive sessions
	// record their own usage (nil for one that has none).
	usageReader func(harnessName string) harness.InteractiveUsageReader
	// startupLog receives startup diagnostics (see SetStartupLog);
	// slowRestartRecord overrides defaultSlowRestartRecord when non-zero.
	startupLog        func(format string, args ...any)
	slowRestartRecord time.Duration
	// restartGitTimeout overrides restartGitTimeout (the constant) when
	// non-zero; restartGitCalls and restartGitTimeouts count the restart
	// path's git calls for its summary.
	restartGitTimeout  time.Duration
	restartGitCalls    atomic.Int64
	restartGitTimeouts atomic.Int64
	// restartJobs is the reconciliation MarkInterrupted left to
	// ReconcileRestart, and restartPending the ids it has yet to finish;
	// both are guarded by mu.
	restartJobs    []restartJob
	restartPending map[string]int
	// callerWorkspaces resolves a root caller's workspace for cwd
	// confinement; guarded by mu.
	callerWorkspaces CallerWorkspaces
}

func (d *Dispatcher) SetCloseFinishedViewer(fn func(Record, func(string) error) (Record, error)) {
	d.mu.Lock()
	d.closeFinishedViewer = fn
	d.mu.Unlock()
}

type runState struct {
	// slotExempt mirrors Record.SlotExempt; fixed at creation, so it is read
	// without the lock (see slotsFor).
	slotExempt bool
	// mcpEnv is the leo MCP environment of the headless child (see
	// Dispatcher.headlessChildMCP); it carries the daemon token, so it is
	// process env only and never persisted or logged.
	mcpEnv map[string]string
	// mcpConfigFile is the private MCP config written for the headless
	// child (claude mcp_servers); complete removes it. Guarded by d.mu.
	mcpConfigFile string
	// scrub replaces the run's resolved secret values in what its child
	// printed before any of it is recorded or returned. It holds values, so
	// it lives in memory only: an interactive run adopted after a daemon
	// restart (adoptRestarted) has none, and its later turns go unredacted.
	scrub          *redact.Secrets
	record         Record
	handle         Handle
	done           chan struct{}
	cancel         context.CancelFunc
	settleDeadline time.Time
	settleStatus   Status
	lastHook       time.Time
	armedTurn      string
	armedUntil     time.Time
	pendingCloses  map[string]pendingClose
	// hookStop is the pending work the newest superseded hook Stop left,
	// until a bridge turn.complete takes it (see ReportSupersededStop).
	hookStop *hookStopWork
	eventIDs []string
	// idMode latches once a hook payload carries a harness id: from then on
	// attribution is by id, and an id-less payload never closes more than
	// the one working turn. Runs whose payloads carry no ids never set it.
	idMode    bool
	idleSince time.Time
	// waitingSince is when the run last entered waiting (see
	// waitingEpisodeLocked); zero after a restart, when HookActivity rules.
	waitingSince time.Time
	// needsInputClearedAt is when the run's last approval request cleared;
	// a stall episode never starts before it (see stallEpisodeLocked).
	needsInputClearedAt time.Time
	// closeReason is why the run is closing on its own (idle, a dead pane or
	// session); its close notice says so once it ends.
	closeReason string
	killPending bool
	// releasing marks a run whose pane is being retired, by a release or by
	// closing on a delivered result (see retirePaneLocked).
	releasing bool
	// reopenUnconfirmed is set while a reopen has yet to hear its harness
	// name the session it resumed; reopenedAt is when it was reopened, which
	// its timeout counts from.
	reopenUnconfirmed bool
	reopenedAt        time.Time
	// liveSession is the session id the run's pane was relaunched under
	// when its bridged claude never connected (see bindRelaunchedSession):
	// a hook naming any other session comes from a claude that pane no
	// longer runs. Empty for every other run.
	liveSession string
	// pgid is the headless command's private process group. It is retained
	// after Wait so worktree cleanup can prove no detached child remains.
	pgid            int
	headlessStarted bool
	// awaitingSlot marks an interactive run accepted while the limiter was
	// full: it has no pane until launchWhenSlotFree claims a slot.
	awaitingSlot bool
	// pendingSteer is the turn id of the run's steer that its session has
	// not been seen to take: at most one at a time (see sendSteerLocked).
	pendingSteer string
	// drainingSteers are the steers a Stop found drained, from that Stop
	// until drainSteersLocked marks them once the turn they steered has
	// closed: that close must not resolve them as orphaned.
	drainingSteers []string
	// agyInterrupted is set when the sweep closed an agy turn from its
	// screen, until agy submits again (see dropLateAgyStopLocked).
	agyInterrupted bool
	// paneOps are the run's queued pane-affecting steps, run in order by a
	// single worker while paneWorker is set (see enqueuePaneOpLocked).
	paneOps    []paneOp
	paneWorker bool
	// killRequested marks a cancellation whose kill is queued: any later op
	// kills the run's pane rather than publish or show it.
	killRequested bool
	// paneWant is where the latest turn event put a managed pane: "split"
	// while an orchestrator turn works in it, viewerHidden once that work
	// ends, and wherever the pane was when a user typed a turn into it
	// (user-typed turns never move a pane). Empty until a turn sets it.
	paneWant string
	// wantPlacement is the placement ("pane", "window" or "background") the
	// run's viewer was last steered to, by its launch or by a flip of its
	// root caller's effective placement (see PollPlacement). Empty until
	// launch decides it.
	wantPlacement string
	// pinned marks a viewer the user parked in a session of their own
	// choosing: it is never moved again.
	pinned bool
	// queuedSend is the run's follow-up turn waiting for a slot, if any.
	queuedSend *queuedSend
	// reconcileQueued is the done channel of a queued, not yet started,
	// placement reconcile, which further nudges coalesce into.
	reconcileQueued <-chan struct{}
	// permissions are the run's pending PermissionRequest hooks, oldest
	// first; permissionSeq numbers their request ids.
	permissions   []*permissionRequest
	permissionSeq int
	// bridgedUsage is a bridged interactive run's usage as its mod reports it.
	bridgedUsage bridgedUsage
	// live is a running interactive claude run's transcript-derived usage.
	live liveUsage
	// adopting marks a run a restarted daemon took over that has not shown
	// activity since: by adoptDeadline it does, or it is settled as
	// "daemon restarted" (see restart_adopt.go).
	adopting      bool
	adoptDeadline time.Time
	// adoptReconcile marks an adopted run whose working turn may have
	// finished while the daemon was down: until a report lands, an idle
	// composer means it did (see reconcileAdoptedLocked).
	adoptReconcile bool
	// adoptWaits holds the open turns of an adopted run that may be paused
	// on background work, whose end no transcript can show: only a report
	// placed on one releases it, and those still held once the adopt
	// deadline has passed with the composer idle are lost (see
	// loseAdoptWaitsLocked).
	adoptWaits map[string]bool
	// adoptSnapshot is the adopted pane's last capture (once adoptSnapped),
	// and adoptIdleSince when its composer was first seen empty.
	adoptSnapshot  string
	adoptSnapped   bool
	adoptIdleSince time.Time
}

// spawn runs f on a goroutine tracked in d.background, so tests can wait for
// the dispatcher to go quiet. f's arguments must be settled by the caller.
func (d *Dispatcher) spawn(f func()) {
	d.background.Add(1)
	go func() {
		defer d.background.Done()
		f()
	}()
}

// NewDispatcher builds a dispatcher recording through rec. A nil recorder
// discards recordings, leaving behavior exactly as it was before consults
// were observable.
// NewDispatcher builds a dispatcher. parent controls the lifetime of accepted
// runs; nil retains the historical background-context behavior for callers
// that do not own a service lifetime.
func NewDispatcher(rec Recorder, parent ...context.Context) *Dispatcher {
	var ctx context.Context
	if len(parent) > 0 {
		ctx = parent[0]
	}
	return NewDispatcherWithOnStart(rec, ctx, nil)
}

// NewDispatcherWithOnStart builds a dispatcher with an optional best-effort
// start hook. Hooks observe accepted runs only and cannot reject a dispatch.
func NewDispatcherWithOnStart(rec Recorder, parent context.Context, onStart func(Record) string, onCollect ...func(Record)) *Dispatcher {
	if rec == nil {
		rec = nopRecorder{}
	}
	daemonCtx := context.Background()
	if parent != nil {
		daemonCtx = parent
	}
	d := &Dispatcher{
		slots:              newSlotLimiter(DefaultMaxConcurrent),
		exempt:             newSlotLimiter(0),
		recorder:           rec,
		ExecCommandContext: exec.CommandContext,
		ProcessCommand:     exec.CommandContext,
		GitCommand:         exec.Command,
		WorktreeSuffix:     worktreeSuffix,
		daemonCtx:          daemonCtx,
		runs:               make(map[string]*runState),
		onStart:            onStart,
		now:                time.Now,
		liveUsage:          defaultLiveUsageConfig(),
		usageReader:        defaultUsageReader,
		waits:              make(map[string]int),
		serial:             make(map[string]*serialLock),
		placement:          NewViewerPlacementCoordinator(),
	}
	if len(onCollect) > 0 {
		d.onCollect = onCollect[0]
	}
	return d
}

// templateNames returns the configured template names, sorted, for use in
// error messages. Returns "(none configured)" when the config has no
// templates so the message never trails off into nothing.
func templateNames(cfg *config.Config) string {
	if len(cfg.Templates) == 0 {
		return "(none configured)"
	}
	names := make([]string, 0, len(cfg.Templates))
	for name := range cfg.Templates {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// newID mints a consult id short enough to read in a table and wide enough
// that collisions across the handful of retained records are not a concern.
// Callers abbreviate it to a unique prefix anyway.
func newID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "d-" + hex.EncodeToString(b[:])
}

// Start validates a dispatch and begins it under the dispatcher context.
// Request contexts govern only validation and the immediate caller, never the
// lifetime of an accepted run.
func (d *Dispatcher) Start(ctx context.Context, cfg *config.Config, req Request) (Started, error) {
	d.ApplyConfig(cfg)
	grant := grantFromParent(d.parentRecord(req.ParentDispatchID))
	if err := checkTargetRequest(req, grant); err != nil {
		return Started{}, err
	}
	// A granted read runs in the target workspace itself, never a worktree
	// of it, so a template's default isolation does not apply.
	if req.TargetAgent == "" && !grant.active() {
		req = withTemplateIsolation(cfg, req)
	}
	if req.Isolation != "" && req.Isolation != "worktree" {
		return Started{}, invalidf("isolation must be empty or \"worktree\"")
	}
	mode := req.Mode
	if mode == "" {
		mode = ModeHeadless
	}
	if mode != ModeHeadless && mode != ModeInteractive {
		return Started{}, invalidf("unknown dispatch mode %q", req.Mode)
	}
	if req.Timeout < 0 {
		return Started{}, invalidf("timeout must be non-negative")
	}
	tmpl, ok := cfg.Templates[req.Template]
	if !ok {
		// List the valid names so a caller that guessed a model name instead
		// of a template ("opus") can retry without a second tool call.
		return Started{}, invalidf("unknown template %q; available templates: %s", req.Template, templateNames(cfg))
	}
	h, err := harness.Get(cfg.TemplateHarness(tmpl))
	if err != nil {
		return Started{}, invalidf("resolving harness for template %q: %v", req.Template, err)
	}
	if !h.SupportsKind(harness.KindTask) {
		return Started{}, invalidf("harness %q does not support one-shot runs", h.Name())
	}
	if err := checkSandboxHarness(grant, req.TargetAgent, h); err != nil {
		return Started{}, err
	}
	if mode == ModeInteractive {
		if h.Name() == "opencode" {
			return Started{}, invalidf("interactive dispatch is not supported by harness %q", h.Name())
		}
		d.mu.Lock()
		rt := d.interactiveRuntime
		d.mu.Unlock()
		if rt == nil {
			return Started{}, invalidf("interactive runtime is not configured")
		}
	}
	model := req.Model
	if model == "" {
		model = cfg.TemplateModel(tmpl)
	}
	if err := h.ValidateModel(model); err != nil {
		return Started{}, invalidf("model for consult: %v", err)
	}
	if req.Effort != "" {
		validator, ok := h.(harness.EffortValidator)
		if !ok {
			return Started{}, invalidf("effort not supported by harness %s", h.Name())
		}
		if err := validator.ValidateEffort(req.Effort); err != nil {
			return Started{}, invalidf("effort for dispatch: %v", err)
		}
	}
	decoded, err := h.DecodeOptions(cfg.TemplateHarnessOptions(tmpl))
	if err != nil {
		return Started{}, invalidf("template %q harness_options: %v", req.Template, err)
	}
	additional, err := NormalizeAdditionalMCPServers(req.AdditionalMCPServers)
	if err != nil {
		return Started{}, invalidf("additional_mcp_servers: %v", err)
	}
	inherited, envSource, err := dispatchEnvironments(cfg, req, d.parentRecord(req.ParentDispatchID))
	if err != nil {
		return Started{}, err
	}
	tmplEnv, secretValues, err := cfg.DispatchLaunchEnv(tmpl, inherited, d.Env)
	if err != nil {
		return Started{}, invalidf("template %q: %v", req.Template, err)
	}
	var warnings []string
	if opts, ok := decoded.(claudeharness.Options); ok {
		decoded, warnings = resolveClaudeDispatchOptions(cfg, tmpl, requestKind(req), opts, tmplEnv, d.LeoMCP, additional)
	} else if len(additional) > 0 {
		// The caller cannot see which harness a role resolves to, so this
		// is a warning, not an error.
		warnings = append(warnings, fmt.Sprintf("additional_mcp_servers ignored: harness %s does not support them", h.Name()))
	}
	// The tree's root caller, exactly as confinement judges it: a nested
	// dispatch inherits its root's identity, whatever name it was given.
	parentID, caller := d.resolveParent(req.ParentDispatchID)
	parentRootCaller := caller
	if caller == "" {
		caller = req.Caller
	}
	rootCaller := caller
	if parentID != "" {
		rootCaller = parentRootCaller
	}
	if req.TargetAgent != "" && !grant.active() {
		if grant, err = d.resolveReadGrant(cfg, req, rootCaller); err != nil {
			return Started{}, err
		}
	}
	if grant.active() {
		if req.Cwd == "" {
			req.Cwd = grant.Workspaces[0]
		}
		if w := codexPermissionWarning(cfg, tmpl, h); w != "" {
			warnings = append(warnings, w)
		}
	}
	if req.Cwd == "" || !filepath.IsAbs(req.Cwd) {
		return Started{}, invalidf("cwd must be an existing absolute directory")
	}
	info, err := os.Stat(req.Cwd)
	if err != nil || !info.IsDir() {
		return Started{}, invalidf("cwd must be an existing absolute directory")
	}

	// Record before competing for a slot, so consults waiting behind the
	// concurrency limit are visible too. Validation failures never ran and
	// are deliberately not recorded.
	kind := requestKind(req)
	timeout := req.Timeout
	if kind == "consult" && timeout == 0 {
		timeout = RunTimeout
	}
	notify := requestKind(req) == "dispatch"
	if notify && req.Notify != nil {
		notify = *req.Notify
	}
	// A nested dispatch is filed under the root agent (caller, above):
	// whatever name the calling subagent inherited, its parent's caller is
	// the root's. Only the record takes it; req.Caller stays the requester's
	// own so viewer placement never resolves the root agent's tmux session
	// for a subagent.
	// A parent the caller named but the daemon cannot resolve is refused, not
	// filed as top-level: otherwise forging or losing the id would shed the
	// read-only restriction. An empty id stays a top-level start.
	tree, err := d.treeOf(req.ParentDispatchID)
	if err != nil {
		return Started{}, err
	}
	// A nested run routes under its parent's recorded profile, whatever the
	// request says, so a tree stays on one profile at any depth.
	if req.ParentDispatchID != "" {
		if req.Profile, warnings, err = d.inheritProfile(cfg, req.ParentDispatchID, warnings); err != nil {
			return Started{}, err
		}
	}
	if err := d.checkReadOnlyParent(cfg, tree, req); err != nil {
		return Started{}, err
	}
	treeAccess, readOnlyRole := treeAccessFor(req.Role, tree)
	// The requested cwd is judged before any worktree is made from it, and
	// against the root caller: a nested dispatch inherits its root's reach.
	// A freshly granted read's cwd is the target workspace Leo chose, so it
	// is not confined; a run under an inherited grant may also use the
	// target workspace.
	if kind == "dispatch" && (!grant.active() || grant.Inherited) {
		// A nested dispatch under a human-started root (no caller) is exempt
		// like its root, whatever caller name the child inherited.
		var extraRoots []string
		if grant.active() {
			extraRoots = grant.Workspaces
		}
		warning, err := d.confineCwd(ctx, cfg, rootCaller, req.Cwd, extraRoots...)
		if err != nil {
			return Started{}, err
		}
		if warning != "" {
			warnings = append(warnings, warning)
		}
	}
	// Admit a nested start atomically with registering it, so concurrent
	// starts cannot overshoot the per-root cap. Held until d.runs has the run.
	d.nestMu.Lock()
	nestHeld := true
	defer func() {
		if nestHeld {
			d.nestMu.Unlock()
		}
	}()
	exempt, err := d.admitNested(parentID)
	if err != nil {
		return Started{}, err
	}
	rec := Record{
		ID: newID(), Caller: caller, ParentDispatchID: parentID, Template: req.Template, Role: req.Role, Profile: req.Profile,
		Kind: kind, Harness: h.Name(), Model: model, Cwd: req.Cwd, Name: req.Name, Timeout: timeout,
		Effort: req.Effort, Warnings: warnings, AdditionalMCPServers: additional,
		Prompt: req.Prompt, Status: StatusQueued, StartedAt: d.now(), Mode: mode,
		Notify: notify, Isolation: req.Isolation, SourceCwd: req.Cwd,
		ReleaseOnFinish: mode == ModeInteractive && kind == "dispatch" && ResolveReleaseOnFinish(req.Role, req.ReleaseOnFinish),
		CallerPaneID:    req.CallerPaneID, CallerHarness: req.CallerHarness, CallerSessionID: req.CallerSessionID, CallerWindowID: req.CallerWindowID,
		CallerBridgeKey: req.CallerBridgeKey, CallerBridgeLaunch: req.CallerBridgeLaunch,
		SlotExempt: exempt, TreeAccess: treeAccess, ReadOnlyRole: readOnlyRole,
		Environments: cfg.DispatchEnvironmentNames(tmpl, inherited), EnvironmentsSource: envSource, InheritedEnvironments: inherited,
		TargetAgent: grant.Agent, TargetGrant: grant.Grant, TargetWorkspaces: grant.Workspaces,
	}
	handle, err := d.recorder.Open(rec)
	if err != nil {
		if req.Isolation == "worktree" {
			return Started{}, fmt.Errorf("recording isolated dispatch metadata: %w", err)
		}
		// Recording is best-effort. An unwritable state directory should
		// cost visibility, not the answer the caller is waiting for.
		fmt.Fprintf(os.Stderr, "consult %s: recording: %v\n", rec.ID, err)
		handle = nopHandle{}
	}
	logDispatchWarnings(rec.ID, req.Template, warnings)
	if grant.active() && !grant.Inherited {
		d.logGrant(rec, rootCaller)
	}
	runCtx, cancel := context.WithCancel(d.daemonCtx)
	state := newRunState(rec, handle, make(chan struct{}), cancel)
	state.scrub = redact.NewSecrets(secretValues)
	if mode == ModeHeadless {
		state.record.Turns = append(state.record.Turns, Turn{TurnID: rec.ID + "#1", Source: TurnSourceOrchestrator, StartedAt: rec.StartedAt, Delivered: true, Text: req.Prompt})
		d.beginUsageInvocationLocked(state)
		if _, ok := state.handle.(interactiveRecordHandle); ok {
			d.persistLocked(state, "turn")
		} else {
			d.persistRecordLocked(state)
		}
	}
	d.mu.Lock()
	d.runs[rec.ID] = state
	d.pruneTerminalRunsLocked()
	d.mu.Unlock()
	d.nestMu.Unlock()
	nestHeld = false
	if req.Isolation == "worktree" {
		if err := d.prepareWorktree(state, req); err != nil {
			d.complete(state, StatusFailed, "", err)
			close(state.done)
			return Started{}, err
		}
		req.Cwd = state.record.Worktree
		rec = cloneRecord(state.record)
	}
	// Only a dispatch is a subagent with leo's tools; a consult is a leaf
	// answer and gets no daemon credentials.
	if rec.Kind == "dispatch" {
		var childEnv map[string]string
		decoded, childEnv = d.headlessChildMCP(cfg, tmpl, decoded, rec.ID)
		state.mcpEnv = childEnv
	}
	decoded = withRunIdentity(decoded, rec.ID)
	spec := harness.LaunchSpec{
		Kind: harness.KindTask, Name: req.Name, Model: model, Effort: req.Effort,
		MaxTurns: cfg.TemplateMaxTurns(tmpl), Workspace: req.Cwd,
		Prompt: requestPrompt(req), Options: decoded, Dispatched: true,
		ReadOnly: readOnlyFor(rec), Env: tmplEnv,
	}
	if spec.Name == "" {
		spec.Name = "dispatch"
	}
	if mode == ModeInteractive {
		spec.Options = withoutPrivateMCP(spec.Options)
	} else if err := d.materializeMCPConfig(state, cfg, &spec); err != nil {
		d.complete(state, StatusFailed, "", err)
		close(state.done)
		d.cleanupWorktree(rec.ID)
		return Started{}, invalidf("writing the %s MCP config: %v", h.Name(), err)
	}
	args, err := h.Args(spec)
	if err != nil {
		d.complete(state, StatusFailed, "", err)
		close(state.done)
		d.cleanupWorktree(rec.ID)
		return Started{}, invalidf("building %s args: %v", h.Name(), err)
	}
	harnessEnv, err := h.Env(spec)
	if err != nil {
		d.complete(state, StatusFailed, "", err)
		close(state.done)
		d.cleanupWorktree(rec.ID)
		return Started{}, invalidf("building %s env: %v", h.Name(), err)
	}
	if mode != ModeInteractive {
		if err := prepareHeadlessFn(h, tmplEnv, d.LeoMCP.Executable()); err != nil {
			d.complete(state, StatusFailed, "", err)
			close(state.done)
			d.cleanupWorktree(rec.ID)
			return Started{}, err
		}
	}
	if mode == ModeInteractive {
		started, startErr := d.startInteractive(runCtx, state, req, h.Name(), model, cfg)
		started.Warnings = warnings
		if startErr != nil && req.Isolation == "worktree" {
			d.cleanupWorktree(rec.ID)
		}
		return started, startErr
	}
	if rec.Kind == "dispatch" && d.onStart != nil {
		if windowID := d.onStart(rec); windowID != "" {
			d.placement.Publish(rec.ID, func() bool {
				d.mu.Lock()
				if strings.HasPrefix(windowID, "%") {
					state.record.ViewerKind, state.record.ViewerPaneID = "split", windowID
				} else {
					state.record.ViewerKind, state.record.ViewerWindowID, state.record.ViewerTitle = "window", windowID, ""
				}
				rec = state.record
				d.mu.Unlock()
				if rh, ok := handle.(recordHandle); ok {
					_ = rh.SetRecord(rec)
				} else if err := handle.SetViewerWindowID(windowID); err != nil {
					fmt.Fprintf(os.Stderr, "dispatch %s: recording viewer: %v\n", rec.ID, err)
				}
				return true
			})
		} else {
			d.placement.Cancel(rec.ID)
		}
	}
	// Take the place in line before returning, so a later send or start cannot
	// overtake this run while its goroutine is still being scheduled.
	waiter, _ := d.slotsFor(state).AcquireOrEnqueue()
	done := state.done // this run's channel; a continuation replaces the field
	d.spawn(func() {
		d.runInvocation(runCtx, state, done, h, model, tmplEnv, args, harnessEnv, req.Cwd, timeout, waiter, nil)
	})
	return Started{ID: rec.ID, Harness: h.Name(), Model: model, Cwd: req.Cwd, Warnings: warnings}, nil
}

// prepareHeadlessFn runs a harness's setup before a headless run (agy: the
// leo plugin). A seam so tests never shell out to a harness CLI.
var prepareHeadlessFn = harness.PrepareHeadless

// materializeMCPConfig writes the run's private MCP config (claude
// mcp_servers) and points spec at it. complete removes the file with the run;
// nothing is written when the options hold no private config.
func (d *Dispatcher) materializeMCPConfig(state *runState, cfg *config.Config, spec *harness.LaunchSpec) error {
	opts, ok := spec.Options.(claudeharness.Options)
	if !ok || !opts.StrictMCPConfigPrivate {
		return nil
	}
	d.mu.Lock()
	path := dispatchMCPConfigPath(cfg.HomePath, state.record.ID)
	state.mcpConfigFile = path
	d.mu.Unlock()
	opts, err := claudeharness.MaterializeStrictMCPConfig(opts, path)
	if err != nil {
		return err
	}
	spec.Options = opts
	return nil
}

func (d *Dispatcher) run(parent context.Context, state *runState, h harness.Harness, model string, env map[string]string, args []string, harnessEnv map[string]string, cwd string, timeout time.Duration) {
	waiter, _ := d.slotsFor(state).AcquireOrEnqueue()
	d.runInvocation(parent, state, state.done, h, model, env, args, harnessEnv, cwd, timeout, waiter, nil)
}

// runInvocation runs one headless process to completion. A non-nil launched
// receives exactly one value (and must have room for it): nil as soon as
// cmd.Start succeeded and the launch is recorded (before the process exits),
// otherwise why the process never started. A failure is sent after the run
// has settled, so a caller that sees the error sees a finished record.
func (d *Dispatcher) runInvocation(parent context.Context, state *runState, done chan struct{}, h harness.Harness, model string, env map[string]string, args []string, harnessEnv map[string]string, cwd string, timeout time.Duration, waiter *slotWaiter, launched chan<- error) {
	defer close(done)
	launchErr := errors.New("dispatch ended before its process started")
	notifyLaunch := func(err error) {
		if launched != nil {
			launched <- err
			launched = nil
		}
	}
	defer func() { notifyLaunch(launchErr) }()
	if waiter != nil {
		select {
		case <-waiter.Ready():
		case <-parent.Done():
			d.slotsFor(state).Cancel(waiter)
			launchErr = parent.Err()
			d.complete(state, StatusCanceled, "", parent.Err())
			return
		}
	}
	defer d.slotsFor(state).Release()
	// A queued run can be canceled at the same instant a concurrency slot
	// opens. Do not publish a misleading running transition in that race.
	if err := parent.Err(); err != nil {
		launchErr = err
		d.complete(state, StatusCanceled, "", err)
		return
	}
	runCtx := parent
	timeoutCancel := func() {}
	if timeout > 0 {
		runCtx, timeoutCancel = context.WithTimeout(parent, timeout)
	}
	defer timeoutCancel()
	binary := h.Binary()
	if p, err := exec.LookPath(binary); err == nil {
		binary = p
	}
	cmd := d.ExecCommandContext(runCtx, binary, args...)
	cmd.Dir = cwd
	d.mu.Lock()
	dispatchID := state.record.ID
	d.mu.Unlock()
	// The leo MCP env (identity, dispatch id, daemon credentials) is leo's
	// alone: reserved variables from the daemon's environment or a template
	// are dropped first, so a child that is not given credentials is truly
	// local-only rather than running on the daemon's, and the child's own
	// values are applied last. Neither can mask the other: the run's own tools (leo MCP, `leo dispatch report`) rely on it
	// to know they are inside a dispatch. LEO_DISPATCH_ID stays authoritative
	// even for a run that has no overlay.
	d.mu.Lock()
	mcpEnv := state.mcpEnv
	d.mu.Unlock()
	cmd.Env = mergedEnv(leomcp.WithoutReserved(os.Environ()), leomcp.WithoutReservedMap(harnessEnv), leomcp.WithoutReservedMap(env), mcpEnv, map[string]string{dispatchIDEnv: dispatchID})
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 10 * time.Second

	// The tee is assigned to both Stdout and Stderr as the *same* Writer
	// value: os/exec only serializes concurrent writes to a shared output
	// when the two are the same value, so this keeps the harness's combined
	// output in order — the behavior CombinedOutput used to supply.
	d.mu.Lock()
	recording := state.scrub.Writer(state.handle)
	d.mu.Unlock()
	tee := &recordingTee{handle: recording}
	if factory, ok := h.(harness.UsageAccounter); ok {
		tee.usage = factory.NewUsageAccumulator()
		tee.onUsage = func(usage *harness.Usage) {
			d.mu.Lock()
			d.applyUsageLocked(state, usage, false)
			d.mu.Unlock()
		}
	}
	cmd.Stdout, cmd.Stderr = tee, tee

	if d.beforeHeadlessStart != nil {
		d.beforeHeadlessStart()
	}
	runErr := cmd.Start()
	if runErr != nil {
		launchErr = fmt.Errorf("starting %s: %w", h.Name(), runErr)
	} else {
		d.mu.Lock()
		d.publishHeadlessLaunchLocked(state)
		if state.record.Isolation == "worktree" {
			state.headlessStarted = true
			state.pgid = startedProcessGroup(cmd)
			state.record.ProcessGroup = state.pgid
		}
		if !state.record.Status.Terminal() {
			state.record.Status = StatusRunning
			state.record.startActive(d.now())
			d.persistRecordLocked(state)
		}
		d.mu.Unlock()
		notifyLaunch(nil)
		runErr = cmd.Wait()
	}
	tee.mu.Lock()
	_ = recording.Flush() // best-effort, as the recording's other writes are
	tee.mu.Unlock()
	parsed, parseErr := h.ParseEvents(bytes.NewReader(tee.Bytes()))
	if parsed.Usage != nil {
		d.mu.Lock()
		d.applyUsageLocked(state, parsed.Usage, true)
		d.mu.Unlock()
	}
	if parsed.SessionID != "" {
		d.mu.Lock()
		state.record.SessionID = parsed.SessionID
		d.persistRecordLocked(state)
		d.mu.Unlock()
	}
	if runCtx.Err() != nil {
		status := StatusTimeout
		if errors.Is(runCtx.Err(), context.Canceled) {
			status = StatusCanceled
		}
		d.complete(state, status, "", fmt.Errorf("consult %s/%s: %w", h.Name(), model, runCtx.Err()))
		return
	}
	if runErr != nil {
		detail := runErr.Error()
		if len(parsed.Errors) > 0 {
			detail += ": " + parsed.Errors[0]
		}
		d.complete(state, StatusFailed, "", fmt.Errorf("consult %s/%s failed: %s", h.Name(), model, detail))
		return
	}
	if parseErr != nil {
		d.complete(state, StatusFailed, "", fmt.Errorf("consult %s/%s returned unreadable output: %w", h.Name(), model, parseErr))
		return
	}
	if parsed.IsError {
		detail := "consultant reported an error"
		if len(parsed.Errors) > 0 {
			detail = strings.Join(parsed.Errors, "; ")
		}
		d.complete(state, StatusFailed, "", fmt.Errorf("consult %s/%s failed: %s", h.Name(), model, detail))
		return
	}
	if parsed.Text == "" {
		d.complete(state, StatusFailed, "", fmt.Errorf("consult %s/%s produced no output", h.Name(), model))
		return
	}
	d.complete(state, StatusDone, parsed.Text, nil)
}

// publishHeadlessLaunchLocked marks a continuation turn (queued or not)
// delivered once its process has actually started. A turn resolved before
// launch (canceled between slot admission and Start) stays undelivered.
func (d *Dispatcher) publishHeadlessLaunchLocked(state *runState) {
	if state.record.Status.Terminal() || len(state.record.Turns) == 0 {
		return
	}
	t := &state.record.Turns[len(state.record.Turns)-1]
	if (!t.Queued && t.Delivered) || t.Outcome != "" {
		return
	}
	t.Queued, t.Delivered, t.SlotHeld = false, true, true
}

// pruneTerminalRunsLocked bounds completed in-memory runs. Records on disk
// remain available through lookup, while active runs are never evicted.
func (d *Dispatcher) pruneTerminalRunsLocked() {
	terminal := make([]*runState, 0, len(d.runs))
	for _, state := range d.runs {
		worktreeResolved := state.record.Isolation != "worktree" || state.record.WorktreeState == WorktreeRemoved
		if state.record.Status.Terminal() && worktreeResolved && !recordHasUnresolvedNotification(state.record) {
			terminal = append(terminal, state)
		}
	}
	if len(terminal) <= RecordsKept {
		return
	}
	sort.Slice(terminal, func(i, j int) bool {
		return terminal[i].record.EndedAt.Before(terminal[j].record.EndedAt)
	})
	for _, state := range terminal[:len(terminal)-RecordsKept] {
		delete(d.runs, state.record.ID)
	}
}

// Wait returns one entry per requested dispatch once all are terminal or the
// supplied timeout expires. It never polls records.
func (d *Dispatcher) Wait(ctx context.Context, ids []string, timeout time.Duration) (entries []Entry) {
	states := make([]*runState, len(ids))
	dones := make([]chan struct{}, len(ids))
	skipCleanup := make([]bool, len(ids))
	defer func() {
		for i := range entries {
			entries[i] = limitWaitEntry(entries[i])
		}
		unlockSerial := d.serialLocks(ids)
		defer unlockSerial()
		for i := range entries {
			if !entries[i].Status.Terminal() {
				continue
			}
			if skipCleanup[i] {
				continue
			}
			rec, ok := d.collectRun(context.Background(), ids[i], states[i], dones[i])
			if !ok {
				continue
			}
			entries[i].Worktree, entries[i].Branch = "", ""
			if rec.WorktreeState == WorktreeKept || rec.WorktreeState == WorktreeDeferred {
				entries[i].Worktree, entries[i].Branch = rec.Worktree, rec.Branch
			}
		}
	}()
	entries = make([]Entry, len(ids))
	turnIDs := make([]string, len(ids))
	keys := make([]string, len(ids))
	d.mu.Lock()
	for i, id := range ids {
		entries[i].ID = id
		runID := strings.SplitN(id, "#", 2)[0]
		state := d.runs[runID]
		if state == nil {
			entries[i].Status = StatusUnknown
			entries[i].Err = fmt.Sprintf("unknown dispatch %s", id)
			continue
		}
		rec := cloneRecord(state.record)
		states[i] = state
		dones[i] = state.done
		if rec.Mode == ModeInteractive {
			turnID := id
			if !strings.Contains(id, "#") {
				for j := len(rec.Turns) - 1; j >= 0; j-- {
					if rec.Turns[j].Source == TurnSourceOrchestrator {
						turnID = rec.Turns[j].TurnID
						break
					}
				}
			}
			turnIDs[i] = turnID
			entries[i] = interactiveEntry(rec, turnID, d.now())
		} else {
			turnID := id
			if !strings.Contains(id, "#") && len(rec.Turns) > 0 {
				turnID = rec.Turns[len(rec.Turns)-1].TurnID
			}
			turnIDs[i] = turnID
			entries[i] = headlessEntry(rec, turnID, d.now())
			if strings.Contains(id, "#") && len(rec.Turns) > 0 && turnID != rec.Turns[len(rec.Turns)-1].TurnID && entries[i].Status.Terminal() {
				skipCleanup[i] = true
			}
		}
		keys[i] = transitionKey(id, rec.Mode, turnIDs[i])
	}
	if d.waitResolvedHook != nil {
		d.waitResolvedHook()
	}
	unregister := d.registerWaitsLocked(keys)
	d.mu.Unlock()
	defer unregister()
	for i, state := range states {
		if state != nil {
			continue
		}
		if rec, _, err := d.lookup(ids[i]); err == nil {
			if rec.Mode == ModeInteractive {
				turnID := ids[i]
				if !strings.Contains(turnID, "#") {
					for j := len(rec.Turns) - 1; j >= 0; j-- {
						if rec.Turns[j].Source == TurnSourceOrchestrator {
							turnID = rec.Turns[j].TurnID
							break
						}
					}
				}
				entries[i] = interactiveEntry(rec, turnID, d.now())
			} else {
				turnID := ids[i]
				if !strings.Contains(turnID, "#") && len(rec.Turns) > 0 {
					turnID = rec.Turns[len(rec.Turns)-1].TurnID
				}
				entries[i] = headlessEntry(rec, turnID, d.now())
			}
		}
	}
	deadline := time.NewTimer(timeout)
	if timeout <= 0 {
		deadline.Stop()
	}
	defer deadline.Stop()
	for {
		// Any waited run needing the orchestrator ends the wait, whatever
		// the others are doing.
		if waitNeedsInput(entries) {
			d.mu.Lock()
			for i := range entries {
				if entries[i].Status == StatusNeedsInput {
					d.suppressNeedsInputNotificationLocked(strings.SplitN(ids[i], "#", 2)[0], entries[i].NeedsInput)
				}
			}
			d.mu.Unlock()
			return entries
		}
		pending := false
		interactivePending := false
		cases := []reflect.SelectCase{{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ctx.Done())}}
		if timeout > 0 {
			cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(deadline.C)})
		}
		for i, state := range states {
			if state != nil && !entries[i].Status.Terminal() && entries[i].Outcome == "" && entries[i].Status != StatusNeedsInput {
				pending = true
				if d.stateRecord(state).Mode == ModeInteractive {
					interactivePending = true
				}
				cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(dones[i])})
			}
		}
		if !pending {
			d.awaitSettled(ctx, deadline, states, dones, entries, skipCleanup)
			return entries
		}
		// Interactive turns complete before their parent session does. Polling
		// here is deliberate: hooks may arrive from an external process and
		// must wake a wait for a specific turn without making the dispatcher
		// own a goroutine per waiter.
		if interactivePending {
			cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(time.After(25 * time.Millisecond))})
		}
		chosen, _, _ := reflect.Select(cases)
		if chosen == 0 || (timeout > 0 && chosen == 1) {
			for i, state := range states {
				if state != nil && !entries[i].Status.Terminal() && entries[i].Outcome == "" {
					rec := d.stateRecord(state)
					if rec.Mode == ModeInteractive {
						entries[i] = interactiveEntry(rec, turnIDs[i], d.now())
					} else {
						entries[i] = headlessEntry(rec, turnIDs[i], d.now())
					}
					if rec.Mode != ModeInteractive && !entries[i].Status.Terminal() && entries[i].Status != StatusQueued {
						entries[i].Status = StatusRunning
						entries[i].Err = ""
					}
				}
			}
			return entries
		}
		for i, state := range states {
			if state != nil {
				rec := d.stateRecord(state)
				if rec.Mode == ModeInteractive {
					entries[i] = interactiveEntry(rec, turnIDs[i], d.now())
				} else {
					entries[i] = headlessEntry(rec, turnIDs[i], d.now())
				}
			}
		}
	}
}

// awaitSettled holds a wait open until each terminal headless run it reports
// has finished writing its recording. A run turns terminal under d.mu but
// persists its final text and closes its recording afterwards; returning in
// between lets the caller observe (and tear down around) a half-finalized
// run. The wait is cut short by ctx or the wait deadline.
func (d *Dispatcher) awaitSettled(ctx context.Context, deadline *time.Timer, states []*runState, dones []chan struct{}, entries []Entry, skipCleanup []bool) {
	for i, state := range states {
		if state == nil || dones[i] == nil || skipCleanup[i] || !entries[i].Status.Terminal() {
			continue
		}
		if d.stateRecord(state).Mode == ModeInteractive {
			continue
		}
		select {
		case <-dones[i]:
		case <-ctx.Done():
			return
		case <-deadline.C:
			return
		}
	}
}

func waitNeedsInput(entries []Entry) bool {
	for _, e := range entries {
		if e.Status == StatusNeedsInput {
			return true
		}
	}
	return false
}

// resolveParent verifies that id names a known dispatch and returns it with
// that dispatch's caller. It returns "" for an id that is empty, malformed, or
// not a dispatch this store knows: a parent is only recorded when it can be
// checked.
func (d *Dispatcher) resolveParent(id string) (parentID, caller string) {
	if !ValidDispatchID(id) {
		return "", ""
	}
	rec, _, err := d.lookup(id)
	if err != nil || rec.Kind != "dispatch" {
		return "", ""
	}
	return rec.ID, rec.Caller
}

// ValidDispatchID reports whether id is shaped like a dispatch id: letters,
// digits, '-' and '_' only, so it is safe as a file name and a shell token.
func ValidDispatchID(id string) bool { return dispatchIDShape.MatchString(id) }

var dispatchIDShape = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func (d *Dispatcher) lookup(id string) (Record, *runState, error) {
	runID := id
	if i := strings.IndexByte(runID, '#'); i >= 0 {
		runID = runID[:i]
	}
	d.mu.Lock()
	state := d.runs[runID]
	d.mu.Unlock()
	if state != nil {
		return d.stateRecord(state), state, nil
	}
	if recorder, ok := d.recorder.(*FileRecorder); ok {
		rec, err := LoadOne(filepath.Dir(recorder.dir), runID)
		if err == nil {
			return rec, nil, nil
		}
	}
	return Record{}, nil, errors.New("not found")
}

func (d *Dispatcher) Get(id string) (Record, error) { rec, _, err := d.lookup(id); return rec, err }

// Collect marks a terminal record as observed by a caller. The collection
// hook is best-effort observability cleanup and must never affect the result.
func (d *Dispatcher) Collect(rec Record) Record {
	unlock := d.serialLocks([]string{rec.ID})
	defer unlock()
	if rec.Status.Terminal() && rec.Isolation == "worktree" {
		d.waitDone(rec.ID)
		rec = d.cleanupWorktree(rec.ID)
	}
	d.collect(rec)
	return rec
}

// collectRun runs the side effects of collecting a terminal run: removing a
// clean isolated worktree (a dirty or unmerged one is kept) and closing a
// successful headless run's viewer. Both leo_wait and an inline completion
// notification collect through it, and a second call is a no-op. observed and
// done are the run state and its done channel as seen when the result was
// read; ok is false when the run is gone or a newer invocation owns it. The
// caller holds the run's serial lock.
func (d *Dispatcher) collectRun(ctx context.Context, id string, observed *runState, done chan struct{}) (rec Record, ok bool) {
	rec, state, err := d.lookup(id)
	if err != nil {
		return rec, false
	}
	if rec.Isolation == "worktree" && observed != nil && done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return rec, false
		}
		rec, state, err = d.lookup(id)
		if err != nil {
			return rec, false
		}
	}
	// A result read for an older terminal turn must not clean up or collect
	// while a newer invocation owns the run.
	if state != nil && state.done != done && !rec.Status.Terminal() {
		return rec, false
	}
	// A parked run is kept whole for a follow-up to reopen; release or the
	// retention sweep cleans it up. Nothing was collected, so a wait reports
	// the retained worktree as is.
	if parked(rec) {
		return rec, false
	}
	rec = d.cleanupWorktree(rec.ID)
	d.collect(rec)
	return rec, true
}

func (d *Dispatcher) collect(rec Record) {
	if d.onCollect != nil {
		d.onCollect(rec)
	}
}

// Records returns the persisted records where available, otherwise the
// dispatcher-owned in-memory records. It supports periodic housekeeping.
func (d *Dispatcher) Records() []Record {
	if recorder, ok := d.recorder.(*FileRecorder); ok {
		records, err := Load(filepath.Dir(recorder.dir))
		if err == nil {
			return records
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	records := make([]Record, 0, len(d.runs))
	for _, state := range d.runs {
		records = append(records, cloneRecord(state.record))
	}
	return records
}

// Prune re-applies the recorder's retention policy during daemon housekeeping.
func (d *Dispatcher) Prune() {
	if recorder, ok := d.recorder.(*FileRecorder); ok {
		recorder.prune(RecordsKept)
	}
}

func (d *Dispatcher) Cancel(id string) (Record, error) {
	rec, state, err := d.lookup(id)
	if err != nil {
		return Record{}, fmt.Errorf("unknown dispatch %s", id)
	}
	if state == nil {
		return rec, nil
	}
	if rec.Isolation == "worktree" {
		return d.terminateReapAndCleanup(id, StatusCanceled)
	}
	if rec.Status.Terminal() {
		return rec, nil
	}
	return d.terminate(id, StatusCanceled)
}

// terminateReapAndCleanup is the only cancellation path that can remove an
// isolated worktree. Serialization prevents another collector from observing
// a terminal status between termination and process reaping.
func (d *Dispatcher) terminateReapAndCleanup(id string, status Status) (Record, error) {
	unlock := d.serialLocks([]string{id})
	defer unlock()
	rec, state, err := d.lookup(id)
	if err != nil {
		return Record{}, fmt.Errorf("unknown dispatch %s", id)
	}
	if state == nil {
		return rec, nil
	}
	if !rec.Status.Terminal() {
		rec, err = d.terminate(id, status)
		if err != nil {
			return rec, err
		}
	}
	d.waitDone(strings.SplitN(id, "#", 2)[0])
	// Once terminal is published the run no longer owns its former numeric
	// PGID. A terminal Cancel therefore only retries cleanup; uncertainty is
	// retained rather than signalling a potentially recycled group.
	return d.cleanupWorktree(rec.ID), nil
}

func (d *Dispatcher) terminate(id string, status Status) (Record, error) {
	rec, state, err := d.lookup(id)
	if err != nil || state == nil || rec.Status.Terminal() {
		return rec, err
	}
	return d.terminateState(state, status), nil
}

// terminateState applies a cancellation to a run that was observed as live.
// The state can finish between that observation and the lock acquisition, so
// it must always re-check the authoritative record while locked.
func (d *Dispatcher) terminateState(state *runState, status Status) Record {
	d.mu.Lock()
	if state.record.Mode == ModeInteractive {
		// Cancellation kills first. Publishing settling first would allow a
		// concurrent hook to observe a partially torn-down session. The kill
		// queues behind any pane op under way, and killRequested makes every
		// later one (a launch still publishing, say) kill instead, so the
		// bounded wait cannot leave a canceled run with a live pane.
		state.killRequested = true
		killed := d.enqueuePaneOpLocked(state, paneOpKill, func() { d.killRunPane(state) })
		d.mu.Unlock()
		d.awaitPaneOp(killed)
		if d.beforeCancelSettle != nil {
			d.beforeCancelSettle()
		}
		d.mu.Lock()
		if !state.record.Status.Terminal() {
			d.beginSettlementLocked(state, status, 0)
			d.finishInteractiveLocked(state, status)
		}
		rec := cloneRecord(state.record)
		d.mu.Unlock()
		return rec
	}
	if state.record.Status.Terminal() {
		rec := state.record
		d.mu.Unlock()
		return rec
	}
	state.record.Status = status
	state.record.EndedAt = d.now()
	state.record.foldActive(state.record.EndedAt)
	turnID := ""
	if state.record.Mode == ModeHeadless && len(state.record.Turns) > 0 {
		t := &state.record.Turns[len(state.record.Turns)-1]
		t.EndedAt, t.Outcome, t.Status = state.record.EndedAt, TurnInterrupted, status
		t.Error, t.Queued = state.record.Error, false
		turnID = t.TurnID
	}
	d.completionCandidateLocked(state, transitionKey(state.record.ID, state.record.Mode, turnID), status)
	d.persistRecordLocked(state)
	rec := cloneRecord(state.record)
	done, cancel := state.done, state.cancel
	cancel = d.currentInvocationCancelLocked(state, done, cancel)
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return rec
}

func (d *Dispatcher) currentInvocationCancelLocked(state *runState, done chan struct{}, cancel context.CancelFunc) context.CancelFunc {
	if state.done == done {
		return cancel
	}
	return nil
}

// Consult preserves the synchronous one-off consultant API over dispatch.
func (d *Dispatcher) Consult(ctx context.Context, cfg *config.Config, req Request) (Result, error) {
	d.ApplyConfig(cfg)
	req.Kind, req.Preamble = "consult", true
	// Under a read grant there is no worktree (Start skips the template's
	// default isolation there too).
	if !grantFromParent(d.parentRecord(req.ParentDispatchID)).active() {
		req = withTemplateIsolation(cfg, req)
	}
	started, err := d.Start(ctx, cfg, req)
	if err != nil {
		return Result{}, err
	}
	entries := d.Wait(ctx, []string{started.ID}, RunTimeout)
	if err := ctx.Err(); err != nil {
		status := StatusCanceled
		if errors.Is(err, context.DeadlineExceeded) {
			status = StatusTimeout
		}
		if req.Isolation == "worktree" {
			_, _ = d.terminateReapAndCleanup(started.ID, status)
		} else {
			_, _ = d.terminate(started.ID, status)
			d.waitDone(started.ID)
		}
		return Result{}, err
	}
	entry := entries[0]
	if entry.Status != StatusDone {
		return Result{}, errors.New(entry.Err)
	}
	return Result{ID: started.ID, Harness: started.Harness, Model: started.Model, Text: entry.Text}, nil
}

func (d *Dispatcher) waitDone(id string) {
	if d.waitDoneHook != nil {
		d.waitDoneHook(id)
	}
	d.mu.Lock()
	state := d.runs[id]
	d.mu.Unlock()
	if state == nil {
		return
	}
	<-state.done
}

// RestartSummary reports what MarkInterrupted processed.
type RestartSummary struct {
	Records int
	// Queued is how many jobs it left to ReconcileRestart.
	Queued int
	// GitTimeouts counts its git calls that ran past the restart timeout.
	GitTimeouts int64
}

// MarkInterrupted settles the persisted in-flight dispatches the previous
// daemon left, adopting or failing each one, so no API ever reads a dead
// daemon's "running". It is the fast pass of a restart's reconciliation:
// records already terminal at shutdown, and the worktree assessments of the
// runs it settles, are queued for ReconcileRestart. In-memory runs belong to
// this process and are untouched.
func (d *Dispatcher) MarkInterrupted() RestartSummary {
	recorder, ok := d.recorder.(*FileRecorder)
	if !ok {
		return RestartSummary{}
	}
	markedAt := d.now()
	timeouts := d.restartGitTimeouts.Load()
	records, _ := Load(filepath.Dir(recorder.dir))
	list := d.memoRestartLister(context.Background())
	queued := 0
	for _, rec := range records {
		if rec.Status.Terminal() {
			d.enqueueRestart(rec.ID, restartTerminal, recordHasUnresolvedNotification(rec))
			queued++
			continue
		}
		tm := d.newRecordTimings()
		queued += d.markInterruptedRecord(recorder, rec, markedAt, tm, list)
		d.warnSlowRecord("MarkInterrupted", rec.ID, tm)
	}
	return RestartSummary{Records: len(records), Queued: queued, GitTimeouts: d.restartGitTimeouts.Load() - timeouts}
}

// markInterruptedRecord settles one record the previous daemon left in
// flight, and returns how many jobs it queued for ReconcileRestart.
func (d *Dispatcher) markInterruptedRecord(recorder *FileRecorder, rec Record, markedAt time.Time, tm *recordTimings, list func(id string) worktreeLister) int {
	stop := tm.start("viewer pane lookup")
	rec = d.reconcileRestartViewer(rec)
	stop()
	if rec.WorktreeState == WorktreeCreating {
		stop = tm.start("worktree reconcile")
		rec = d.reconcileCreating(rec, list(rec.ID))
		stop()
	}
	if rec.Mode == ModeInteractive {
		stop = tm.start("interactive restore")
		defer stop()
		return d.restoreInteractive(rec)
	}
	rec.Error, rec.EndedAt = "daemon restarted", markedAt
	if rec.Mode == "" {
		rec.Mode = ModeHeadless
	}
	rec.Status = StatusFailed
	if len(rec.Turns) == 0 {
		synthesizeOpeningTurn(&rec)
	}
	for i := range rec.Turns {
		if rec.Turns[i].Outcome == "" {
			rec.Turns[i].Outcome, rec.Turns[i].Status = TurnInterrupted, StatusFailed
			rec.Turns[i].Error, rec.Turns[i].EndedAt = "daemon restarted", markedAt
			rec.Turns[i].SlotHeld, rec.Turns[i].Queued = false, false
		}
	}
	if rec.Isolation == "worktree" && rec.WorktreeState != WorktreeRemoved {
		rec.WorktreeState = WorktreeDeferred
	}
	rec.foldActive(markedAt)
	stop = tm.start("settle")
	defer stop()
	d.mu.Lock()
	d.addRestartCandidates(&rec)
	d.mu.Unlock()
	return d.persistRestartSettle(recorder, rec)
}

// closeRestartPane kills the pane a restart found still standing. The
// worktree cleanup its run is then due is left to the caller.
func (d *Dispatcher) closeRestartPane(rec Record) (Record, error) {
	rt := d.interactiveRuntime
	return d.closeRecordedPaneThen(rec, rec.PaneID, rt.Kill, runtimeLayout(rt), func(rec Record) Record { return rec })
}

// trackRestartKill retains a terminal record solely to retry cleanup. Terminal
// records normally prune immediately, but a failed kill must not strand its pane.
func (d *Dispatcher) trackRestartKill(rec Record) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.runs[rec.ID] == nil {
		var handle Handle = nopHandle{}
		if recorder, ok := d.recorder.(*FileRecorder); ok {
			handle = &restoredNotificationHandle{dir: recorder.dir, rec: rec}
		}
		done := make(chan struct{})
		close(done)
		state := newRunState(rec, handle, done, nil)
		state.killPending = true
		d.runs[rec.ID] = state
		return
	}
	d.runs[rec.ID].killPending = true
}

// finish closes a recording. A recording failure is reported to the daemon
// log rather than returned: it must not turn a good answer into an error,
// nor mask the failure that actually ended the consult.
func finish(handle Handle, id string, status Status, cause error) {
	if err := handle.Close(status, cause); err != nil {
		fmt.Fprintf(os.Stderr, "consult %s: recording: %v\n", id, err)
	}
}

// recordingTee fans the harness's output into an in-memory buffer, parsed
// for the final result, and the consult's recording, read back live by
// `leo consult watch`.
//
// The mutex is redundant while this value is assigned to both cmd.Stdout
// and cmd.Stderr (os/exec then copies on a single goroutine) and is kept
// deliberately: swapping in an io.MultiWriter here would otherwise
// reintroduce a data race silently. See internal/run/runner.go's syncBuffer
// for the case where exactly that happened.
type recordingTee struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	handle  io.Writer
	usage   harness.UsageAccumulator
	pending []byte
	onUsage func(*harness.Usage)
}

func (t *recordingTee) Write(p []byte) (int, error) {
	t.mu.Lock()
	t.buf.Write(p)
	var snapshots []*harness.Usage
	if t.usage != nil {
		t.pending = append(t.pending, p...)
		for {
			i := bytes.IndexByte(t.pending, '\n')
			if i < 0 {
				break
			}
			line := bytes.TrimSpace(t.pending[:i])
			t.pending = t.pending[i+1:]
			if len(line) > 0 {
				t.usage.AddLine(line)
				snapshots = append(snapshots, t.usage.Usage())
			}
		}
	}
	// Recording is best-effort; the handle reports failures from Close.
	_, _ = t.handle.Write(p)
	t.mu.Unlock()
	// Persisting can perform file I/O; do it after releasing the tee mutex so
	// a recorder callback can never block a concurrent stdout/stderr writer.
	if t.onUsage != nil {
		for _, usage := range snapshots {
			t.onUsage(usage)
		}
	}
	return len(p), nil
}

// Bytes returns a copy. Handing back the buffer's live slice under the
// lock would be false comfort: the caller would read it unlocked, so the
// very concurrency the mutex above guards against would still corrupt it.
func (t *recordingTee) Bytes() []byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	return bytes.Clone(t.buf.Bytes())
}

func mergedEnv(base []string, overlays ...map[string]string) []string {
	values := make(map[string]string, len(base))
	order := make([]string, 0, len(base))
	for _, entry := range base {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, exists := values[key]; !exists {
			order = append(order, key)
		}
		values[key] = value
	}
	for _, overlay := range overlays {
		for key, value := range overlay {
			if _, exists := values[key]; !exists {
				order = append(order, key)
			}
			values[key] = value
		}
	}
	out := make([]string, 0, len(values))
	for _, key := range order {
		out = append(out, key+"="+values[key])
	}
	return out
}
