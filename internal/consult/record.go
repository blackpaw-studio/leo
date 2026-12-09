package consult

import (
	"encoding/json"
	"io"
	"time"
)

// Status is a consult's lifecycle state. A consult is recorded as queued
// before it competes for a concurrency slot, so consults waiting behind the
// limit are visible too.
type Status string

const (
	StatusUnknown  Status = "unknown"
	StatusQueued   Status = "queued"
	StatusRunning  Status = "running"
	StatusDone     Status = "done"
	StatusFailed   Status = "failed"
	StatusTimeout  Status = "timeout"
	StatusCanceled Status = "canceled"
	StatusIdle     Status = "idle"
	StatusSettling Status = "settling"
	StatusClosed   Status = "closed"
	StatusReleased Status = "released"
)

// Terminal reports whether the consult has finished, however it ended.
func (s Status) Terminal() bool {
	switch s {
	case StatusDone, StatusFailed, StatusTimeout, StatusCanceled, StatusClosed, StatusReleased:
		return true
	}
	return false
}

// Mode selects the dispatch execution model. The empty value is intentionally
// headless so records written before interactive dispatch remain compatible.
type Mode string

const (
	ModeHeadless    Mode = "headless"
	ModeInteractive Mode = "interactive"
)

type TurnSource string

const (
	TurnSourceOrchestrator TurnSource = "orchestrator"
	TurnSourceUser         TurnSource = "user"
)

type TurnOutcome string

const (
	TurnFinished    TurnOutcome = "finished"
	TurnInterrupted TurnOutcome = "interrupted"
	TurnLost        TurnOutcome = "lost"
	TurnRejected    TurnOutcome = "rejected"
	// TurnReleased ends a turn its run was released out from under before it
	// produced a result: a turn waiting on background work that never woke.
	TurnReleased TurnOutcome = "released"
)

type Turn struct {
	TurnID    string     `json:"turn_id"`
	Source    TurnSource `json:"source"`
	StartedAt time.Time  `json:"started_at"`
	EndedAt   time.Time  `json:"ended_at,omitzero"`
	Delivered bool       `json:"delivered"`
	SlotHeld  bool       `json:"slot_held"`
	// Queued marks an orchestrator follow-up accepted while every slot was
	// busy: it is open but has not been sent to the pane yet.
	Queued bool `json:"queued,omitempty"`
	// Steer marks a message sent into the turn already running (see
	// SteeredInto) rather than as a follow-up of its own: it opens no
	// harness turn and holds no slot, and resolves with the Stop that
	// covered it.
	Steer bool `json:"steer,omitempty"`
	// SteeredInto is the turn a steer was sent into.
	SteeredInto string `json:"steered_into,omitempty"`
	// SteerFate is how a delivered steer reached the session: folded into
	// the turn it steered, or drained as a turn of its own (see
	// steerFolded, steerDrained); "" while it is unseen or riding.
	SteerFate     string      `json:"steer_fate,omitempty"`
	Outcome       TurnOutcome `json:"outcome,omitempty"`
	Status        Status      `json:"status,omitempty"`
	Error         string      `json:"error,omitempty"`
	Text          string      `json:"text,omitempty"`
	HarnessTurnID string      `json:"harness_turn_id,omitempty"`
	// ObservedEffort is the latest effort the harness reported in the turn.
	ObservedEffort string `json:"observed_effort,omitempty"`
	// Pending is the background work this turn's Stop left in flight: the
	// turn is paused, not done, until that work wakes it. The run's
	// PendingWork is the first open turn's, derived from the turns.
	Pending *PendingWork `json:"pending_work,omitempty"`
	// PendingTaskIDs are the tracked background tasks (see BackgroundTask)
	// that were live when Pending was set: the ones whose end lowers this
	// turn's wait. A turn without them (none were tracked, or an older leo
	// saved it) is never lowered by a tracker prune.
	PendingTaskIDs []string `json:"pending_task_ids,omitempty"`
	// WaitText is what each Stop that paused this turn on background work
	// said, in order; the turn's result leads with it so the closing Stop's
	// reply does not replace it.
	WaitText []string `json:"wait_text,omitempty"`
	// FinalText is the closing Stop's text when WaitText preceded it and Text
	// is the two joined; the inline notification keeps it whole when the
	// joined result overflows its cap.
	FinalText string `json:"final_text,omitempty"`
	// HarnessKeys are the namespaced harness ids this turn answers to (see
	// harnessKey); a wake adds a second. They are kept on the record so a
	// restarted daemon still routes a completion under any of them.
	HarnessKeys []string `json:"harness_keys,omitempty"`
	// ResultCollectedAt is when this turn's complete result reached the
	// caller (an inline notification that carried it whole, or a leo_wait
	// that returned it untruncated) and the run's pane closed on it.
	ResultCollectedAt time.Time `json:"result_collected_at,omitzero"`
	armedAt           time.Time
	// commandID is the bridge command a sent turn travels under, which its
	// turn.start names. submitted is the normalized prompt of the submit
	// that started it.
	commandID string
	submitted string
	// steerAckDue is when an unseen steer the runtime handed over without
	// an ack of its own (a paste) must have shown its submit by.
	steerAckDue time.Time
}

// InvocationUsage keeps a native invocation's provisional/final accounting
// separate. This lets continuation add an invocation while final provider
// totals replace only that invocation's live snapshot.
type InvocationUsage struct {
	// StartedAt is when this invocation's pane began counting: a harness that
	// keeps one session record across reopens is read from here, so an
	// invocation never takes the earlier panes' history. Zero when unknown.
	StartedAt    time.Time `json:"started_at,omitzero"`
	InputTokens  *int64    `json:"input_tokens,omitempty"`
	OutputTokens *int64    `json:"output_tokens,omitempty"`
	CostUSD      *float64  `json:"cost_usd,omitempty"`
	UsageTurns   *int      `json:"usage_turns,omitempty"`
	ToolCalls    *int      `json:"tool_calls,omitempty"`
	Incomplete   bool      `json:"incomplete,omitempty"`
	Completed    bool      `json:"completed,omitempty"`
}

type WorktreeState string

const (
	WorktreeCreating WorktreeState = "creating"
	WorktreePresent  WorktreeState = "present"
	WorktreeRemoved  WorktreeState = "removed"
	// WorktreeKept holds work worth keeping: uncommitted changes, commits no
	// other ref has, or a worktree whose state could not be verified. It is
	// re-evaluated at every terminal transition and by `leo dispatch prune`,
	// so records written when "kept" also meant "deferred" still clean up.
	WorktreeKept WorktreeState = "kept"
	// WorktreeDeferred is a cleanup postponed because a writer may still be
	// live (the pane is alive or its liveness uncertain, a headless process
	// group may remain). Nothing is known about the work itself; it is
	// retried once the writer is gone.
	WorktreeDeferred WorktreeState = "deferred"
)

// Record describes one consult. It is persisted next to the consult's event
// stream so `leo consult list` can report in-flight work without asking the
// daemon. The final answer is deliberately not duplicated here: it is the
// last event in the stream.
type Record struct {
	ID       string `json:"id"`
	Caller   string `json:"caller,omitempty"`
	Template string `json:"template"`
	Role     string `json:"role,omitempty"`
	Profile  string `json:"profile,omitempty"`
	Harness  string `json:"harness"`
	Model    string `json:"model"`
	Effort   string `json:"effort,omitempty"`
	// ObservedEffort is the effort the harness last reported running at,
	// which may be its default (no Effort requested) or a downgrade.
	ObservedEffort string `json:"observed_effort,omitempty"`
	Kind           string `json:"kind"`
	Cwd            string `json:"cwd"`
	Name           string `json:"name,omitempty"`
	// Warnings are the non-fatal launch problems Started reported.
	Warnings      []string      `json:"warnings,omitempty"`
	Prompt        string        `json:"prompt"`
	Status        Status        `json:"status"`
	StartedAt     time.Time     `json:"started_at"`
	EndedAt       time.Time     `json:"ended_at,omitzero"`
	ActiveSeconds float64       `json:"active_seconds"`
	RunningSince  *time.Time    `json:"running_since"`
	Error         string        `json:"error,omitempty"`
	Text          string        `json:"text,omitempty"`
	Timeout       time.Duration `json:"timeout,omitempty"`
	// ViewerWindowID identifies the optional tmux viewer so lifecycle cleanup
	// can survive a daemon restart.
	ViewerWindowID string `json:"viewer_window_id,omitempty"`
	ViewerPaneID   string `json:"viewer_pane_id,omitempty"`
	ViewerKind     string `json:"viewer_kind,omitempty"`
	ViewerTitle    string `json:"viewer_title,omitempty"`
	Mode           Mode   `json:"mode,omitempty"`
	PaneID         string `json:"pane_id,omitempty"`
	SessionID      string `json:"session_id,omitempty"`
	// TranscriptPath is where the run's hooks last said its transcript is,
	// kept so a restarted daemon can read an adopted run's session.
	TranscriptPath  string `json:"transcript_path,omitempty"`
	Notify          bool   `json:"notify"`
	CallerPaneID    string `json:"caller_pane_id,omitempty"`
	CallerHarness   string `json:"caller_harness,omitempty"`
	CallerSessionID string `json:"caller_session_id,omitempty"`
	CallerWindowID  string `json:"caller_window_id,omitempty"`
	CallerBridgeKey string `json:"caller_bridge_key,omitempty"`
	// ParentDispatchID is the dispatch that started this one, set for any
	// nested dispatch (headless parents included). Records written before it
	// existed name their parent only through CallerBridgeKey.
	ParentDispatchID string `json:"parent_dispatch_id,omitempty"`
	// TreeAccess is whether this run sits in a read-only dispatch tree
	// (TreeReadOnly) or a write-capable one (TreeWritable), fixed when it
	// started from its own role and its verified parent's TreeAccess. It is the
	// durable tombstone of the ancestry: children read it instead of walking
	// parents, so pruning an ancestor's record cannot lift the restriction.
	// ReadOnlyRole is the role that put it there: this run's own when that is
	// read-only, else the inherited one. Records from before the guard have
	// neither.
	TreeAccess   string `json:"tree_access,omitempty"`
	ReadOnlyRole string `json:"read_only_role,omitempty"`
	// Environments is the run's effective ordered environment names (the
	// template's, then the inherited layer), never values; a nested dispatch
	// inherits it. EnvironmentsSource says where the inherited layer came
	// from, and InheritedEnvironments is that layer, reused on continuation.
	Environments          []string `json:"environments,omitempty"`
	EnvironmentsSource    string   `json:"environments_source,omitempty"`
	InheritedEnvironments []string `json:"inherited_environments,omitempty"`
	// AdditionalMCPServers is the caller-requested extra MCP server list,
	// kept so continuations and reopens rebuild the same effective set.
	AdditionalMCPServers []string `json:"additional_mcp_servers,omitempty"`
	// TargetAgent is the agent whose workspace this run reads under a read
	// grant (target_agent), set on the granted run and inherited by every
	// run beneath it. TargetGrant is the share.readable_by entry that
	// admitted it ("caller:none" / "api_client:<name>" for exempt callers),
	// and TargetWorkspaces the target workspace as configured and
	// symlink-resolved: the read-only sandbox continuations reapply.
	TargetAgent      string   `json:"target_agent,omitempty"`
	TargetGrant      string   `json:"target_grant,omitempty"`
	TargetWorkspaces []string `json:"target_workspaces,omitempty"`
	// SlotExempt marks a run started under a live dispatch: it takes no slot
	// from the shared pool (its parent holds its own while it waits), and is
	// bounded by the per-root descendant cap instead.
	SlotExempt bool `json:"slot_exempt,omitempty"`
	// CallerBridgeLaunch is the caller's launch id (see
	// Request.CallerBridgeLaunch): a digest, never the launch token.
	CallerBridgeLaunch string            `json:"caller_bridge_launch,omitempty"`
	InputTokens        *int64            `json:"input_tokens,omitempty"`
	OutputTokens       *int64            `json:"output_tokens,omitempty"`
	CostUSD            *float64          `json:"cost_usd,omitempty"`
	UsageTurns         *int              `json:"usage_turns,omitempty"`
	ToolCalls          *int              `json:"tool_calls,omitempty"`
	UsageIncomplete    bool              `json:"usage_incomplete,omitempty"`
	UsageInvocations   []InvocationUsage `json:"usage_invocations,omitempty"`
	Isolation          string            `json:"isolation,omitempty"`
	Worktree           string            `json:"worktree,omitempty"`
	Branch             string            `json:"branch,omitempty"`
	BaseCommit         string            `json:"base_commit,omitempty"`
	SourceCwd          string            `json:"source_cwd,omitempty"`
	RepositoryRoot     string            `json:"repository_root,omitempty"`
	WorktreeState      WorktreeState     `json:"worktree_state,omitempty"`
	// BranchTip is the tip of Branch when cleanup deleted it along with the
	// worktree (its commits being reachable from another ref). A follow-up
	// uses it to tell whether the branch can be recreated from BaseCommit.
	BranchTip string `json:"branch_tip,omitempty"`
	// ProcessGroup is the headless command's private process group, kept
	// for an isolated run so a later process (prune) can tell whether a
	// writer may still be alive. Zero when unknown.
	ProcessGroup  int                     `json:"process_group,omitempty"`
	Notifications map[string]Notification `json:"notifications,omitempty"`
	Turns         []Turn                  `json:"turns,omitempty"`
	Steered       bool                    `json:"steered,omitempty"`
	// NeedsInput is what a needs_input run waits on (see RequestPermission).
	NeedsInput *NeedsInput `json:"needs_input,omitempty"`
	// PendingWork is the background work a waiting run is paused on.
	PendingWork *PendingWork `json:"pending_work,omitempty"`
	// BackgroundTasks are the background Bash tasks the run started and has
	// not seen end.
	BackgroundTasks []BackgroundTask `json:"background_tasks,omitempty"`
	HookActivity    time.Time        `json:"-"`
	// OpenTools are the tool calls PreToolUse has announced and no
	// PostToolUse has settled, by tool_use_id, with when each started. A
	// foreground tool sends no hooks until it ends, so a non-empty set keeps
	// a quiet run from reading stalled (see turnStalled). Copy-on-write:
	// never mutate a map a Record copy may share.
	OpenTools map[string]time.Time `json:"-"`
	// ReleaseOnFinish is the resolved release_on_finish setting: an
	// interactive run closes its pane once a turn's complete result has
	// reached the caller, and is kept (Retained) for a follow-up to reopen.
	// ReleasedOnFinish marks a run an older leo released on finish.
	ReleaseOnFinish  bool `json:"release_on_finish"`
	ReleasedOnFinish bool `json:"released_on_finish,omitempty"`
	// Retained marks a closed interactive run whose pane closed because its
	// result was delivered (see parked): its session, cwd and worktree are
	// kept, nothing may clean them up, and a follow-up reopens the pane.
	// Release or the retention sweep ends it.
	Retained bool `json:"retained,omitempty"`
	// ResumeError is why a reopen of this run could not resume its session;
	// once set the run is no longer resumable.
	ResumeError string `json:"resume_error,omitempty"`
	// ReleaseReason says why a released run was released: ReleaseReasonManual
	// (leo_release) or ReleaseReasonRetention (the retention sweep). Older
	// records name a release_on_finish release with ReleasedOnFinish instead.
	ReleaseReason string `json:"release_reason,omitempty"`
	// AdoptedAt is when a restarted daemon took the run over from the one
	// that launched it, its pane having survived the restart.
	AdoptedAt time.Time `json:"adopted_at,omitzero"`
}

func (r *Record) startActive(now time.Time) {
	if r.RunningSince != nil {
		return
	}
	t := now
	r.RunningSince = &t
}

func (r *Record) foldActive(now time.Time) {
	if r.RunningSince == nil {
		return
	}
	if elapsed := now.Sub(*r.RunningSince).Seconds(); elapsed > 0 {
		r.ActiveSeconds += elapsed
	}
	r.RunningSince = nil
}

// LiveActiveSeconds returns accumulated working time without mutating r.
func (r Record) LiveActiveSeconds(now time.Time) float64 {
	if r.RunningSince == nil {
		return r.ActiveSeconds
	}
	elapsed := now.Sub(*r.RunningSince).Seconds()
	if elapsed < 0 {
		elapsed = 0
	}
	return r.ActiveSeconds + elapsed
}

// Elapsed reports how long the consult ran, or has been running so far.
func (r Record) Elapsed(now time.Time) time.Duration {
	if !r.EndedAt.IsZero() {
		return r.EndedAt.Sub(r.StartedAt)
	}
	return now.Sub(r.StartedAt)
}

// StaleAfter is how long past its own deadline a consult may sit
// non-terminal before it is presumed abandoned. Nothing updates a record
// once the daemon dies, and killing the daemon is routine — `leo update`
// and `leo service restart` both SIGKILL it — so without this a consult in
// flight at the wrong moment would stay "running" forever: a permanent
// phantom in `leo consult list`, a `leo consult watch` that never returns,
// and a retention budget that never reclaims the slot.
const StaleAfter = RunTimeout + 2*time.Minute

// Stale reports whether an unfinished consult has outlived any plausible
// run and should be treated as abandoned.
func (r Record) Stale(now time.Time) bool {
	if r.Mode == ModeInteractive {
		return false
	}
	if r.Status.Terminal() {
		return false
	}
	if r.Timeout > 0 {
		return now.Sub(r.StartedAt) > r.Timeout+2*time.Minute
	}
	// Records written before kinds were introduced are consult records.
	return r.Kind != "dispatch" && now.Sub(r.StartedAt) > StaleAfter
}

// Settled reports whether a consult has stopped changing, whether it
// finished or was abandoned. Callers waiting on a consult should stop here.
func (r Record) Settled(now time.Time) bool {
	return r.Status.Terminal() || r.Stale(now)
}

// streamEvent is one line of <id>.ndjson. Leo owns this framing rather than
// teeing the harness output verbatim because timestamps have to survive
// replay and no harness emits them. `jq .d` recovers the raw stream.
type streamEvent struct {
	// T is seconds since the consult started.
	T float64 `json:"t"`
	// D is the harness event verbatim, when the line was parseable JSON.
	D json.RawMessage `json:"d,omitempty"`
	// Raw carries a line that was not JSON — harness crash output and
	// stderr chatter, which otherwise vanishes into an error string.
	Raw string `json:"raw,omitempty"`
}

// Recorder persists consult records and their event streams.
type Recorder interface {
	// Open registers a consult and returns a handle whose Writer receives
	// the harness's raw output as it arrives.
	Open(Record) (Handle, error)
	Resume(Record) (Handle, error)
}

// Handle is one consult's open recording. Writes are best-effort: a
// recording failure is reported from Close rather than disturbing the
// consult itself.
type Handle interface {
	io.Writer
	SetStatus(Status) error
	SetText(string) error
	SetViewerWindowID(string) error
	Close(Status, error) error
}

type recordHandle interface {
	SetRecord(Record) error
}

// nopRecorder discards everything, so a Dispatcher built without a recorder
// behaves exactly as it did before recording existed.
type nopRecorder struct{}

func (nopRecorder) Open(Record) (Handle, error)   { return nopHandle{}, nil }
func (nopRecorder) Resume(Record) (Handle, error) { return nopHandle{}, nil }

type nopHandle struct{}

func (nopHandle) Write(p []byte) (int, error)    { return len(p), nil }
func (nopHandle) SetStatus(Status) error         { return nil }
func (nopHandle) SetText(string) error           { return nil }
func (nopHandle) SetViewerWindowID(string) error { return nil }
func (nopHandle) Close(Status, error) error      { return nil }
