// Package observe exposes read-only, live views of the Leo fleet: a point-in-time
// snapshot of agents and tasks, plus a stream of events describing changes to it.
//
// The package is deliberately consumer-agnostic. It answers "what is running and what is
// it doing", and nothing about how any particular consumer wants to display that. See
// docs/specs/2026-07-31-observability-api.md for the wire contract these types serialize
// to; the JSON tags here are that contract and must evolve additively.
package observe

import (
	"encoding/json"
	"strconv"
	"time"

	"github.com/blackpaw-studio/leo/internal/brief"
)

// SnapshotVersion is the contract version carried in every snapshot. Consumers use it to
// reject a payload shaped by an incompatible future Leo. Additive field changes keep the
// same version; removals or renames require a new one.
const SnapshotVersion = 1

// Snapshot is the whole observable world at one instant, served by GET /api/v1/state.
type Snapshot struct {
	// Meta orders the snapshot against the event stream: it reflects every
	// event with seq <= Meta.Seq (and may already reflect later ones), so a
	// client applies only events whose seq is greater. The bus has no replay,
	// so a client subscribes to the stream first and fetches the snapshot
	// second (refetching if hello.seq is greater than Meta.Seq). Advertised by
	// the state_seq feature.
	Meta       SnapshotMeta `json:"meta"`
	Version    int          `json:"version"`
	ServerTime time.Time    `json:"server_time"`
	LeoVersion string       `json:"leo_version"`
	Agents     []Agent      `json:"agents"`
	Tasks      []Task       `json:"tasks"`
	RecentRuns []TaskRun    `json:"recent_runs"`
	// RecentMessages are recent agent-to-agent message pairs (names and
	// timestamps only, never content), so a consumer connecting mid-
	// conversation can seed what it missed rather than waiting for the next
	// message. Bounded by MaxRecentMessages and RecentMessageWindow.
	RecentMessages []AgentMessage `json:"recent_messages"`
	// Dispatches are live leo dispatches plus those ended within
	// DispatchLinger, flat: clients build the tree from ParentDispatchID.
	// Always present: empty when there are none or no dispatch source.
	Dispatches []Dispatch `json:"dispatches"`
}

// SnapshotMeta is the snapshot's place in the event stream.
type SnapshotMeta struct {
	Seq uint64 `json:"seq"`
}

// WithoutAttentionContent returns the snapshot with every agent's
// conversation-derived text removed (see Agent.WithoutContent); the receiver
// is not modified.
func (s Snapshot) WithoutAttentionContent() Snapshot {
	agents := make([]Agent, len(s.Agents))
	for i, a := range s.Agents {
		agents[i] = a.WithoutContent()
	}
	s.Agents = agents
	return s
}

// WithoutContent returns a with the free text derived from its conversation
// removed, for a reader that may see that the agent needs attention or is
// busy but not what it said or is doing: the attention reason's input and
// detail and the attention preview, the current action's detail, and its
// tasks' title and status. The receiver is not modified.
func (a Agent) WithoutContent() Agent {
	a.Attention = a.Attention.WithoutReasonContent()
	a.CurrentAction = a.CurrentAction.WithoutDetail()
	a.Tasks = withoutTaskText(a.Tasks)
	a.Brief = nil
	return a
}

// Status is an agent's lifecycle state, mirroring the supervisor's own vocabulary.
type Status string

const (
	StatusStarting Status = "starting"
	StatusRunning  Status = "running"
	StatusStopped  Status = "stopped"
	// StatusRestoring: the daemon is still restoring agents at boot and this
	// one is awaiting it; it is neither live nor deliberately stopped.
	// Only reported before the daemon is ready (FeatureAgentStatusRestoring).
	StatusRestoring Status = "restoring"
)

// Activity is an agent's live work state, derived from tmux session activity. It is
// orthogonal to Status: a running agent is frequently idle.
type Activity string

const (
	// ActivityWorking means the agent's tmux session produced output or took input
	// within the idle threshold.
	ActivityWorking Activity = "working"
	// ActivityIdle means the session has been quiet for longer than the idle threshold.
	ActivityIdle Activity = "idle"
	// ActivityUnknown means there is nothing to measure — no tmux session, or the agent
	// is not running.
	ActivityUnknown Activity = "unknown"
)

// Agent is one supervised agent as an observer sees it.
type Agent struct {
	Name      string `json:"name"`
	Template  string `json:"template,omitempty"`
	Repo      string `json:"repo,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Branch    string `json:"branch,omitempty"`
	Model     string `json:"model,omitempty"`
	Harness   string `json:"harness,omitempty"`

	Status   Status   `json:"status"`
	Activity Activity `json:"activity"`
	Restarts int      `json:"restarts"`
	// WakeOnMessage is only meaningful when Status is StatusStopped: true
	// means the agent was idle-swept and an inbound message auto-wakes it;
	// false means either it is not dormant at all, or it was dormant by a
	// manual stop and stays that way until an operator restarts it
	// explicitly. Always present (no omitempty) so a consumer can read the
	// manually-stopped case as an explicit false rather than an absent
	// field. Set only via AgentDormancy, which enforces this pairing —
	// never assign Status and WakeOnMessage independently.
	WakeOnMessage bool `json:"wake_on_message"`
	// MovedTo is the host a stopped agent was moved to; its Status stays
	// StatusStopped. Absent for an agent that lives here.
	MovedTo string `json:"moved_to,omitempty"`
	// MovedAt is when MovedTo was set. Absent whenever MovedTo is.
	MovedAt *time.Time `json:"moved_at,omitempty"`

	StartedAt time.Time `json:"started_at"`
	// SpawnedAt is when the agent was first created; StartedAt moves with each
	// restart. Absent when the agent has no recorded spawn time.
	SpawnedAt      *time.Time `json:"spawned_at,omitempty"`
	LastActivityAt *time.Time `json:"last_activity_at,omitempty"`

	CurrentAction *Action `json:"current_action"`

	// Attention is absent when the agent has no attention source.
	Attention *AgentAttention `json:"attention,omitempty"`

	// Usage is the bridged agent's token and cost totals; absent without a
	// bridge feed reading for it.
	Usage *AgentUsage `json:"usage,omitempty"`
	// Outstanding counts the children still running for this agent; absent
	// when nothing reports any.
	Outstanding *Outstanding `json:"outstanding,omitempty"`
	// Bridge is the claude mod bridge's link state; empty (omitted) for
	// non-claude harnesses.
	Bridge BridgeState `json:"bridge,omitempty"`

	// Environments is the agent's effective ordered list of named
	// environments (names only, never values): its own override, else its
	// template's (or task's) default, else the defaults. Always present.
	Environments []string `json:"environments"`
	// EnvironmentsSource is "override" when the agent was given its own list
	// at spawn or by set-environment, else "default".
	EnvironmentsSource string `json:"environments_source"`
	// EnvironmentError is why the agent's environments cannot be resolved
	// from current config (a named environment was deleted), else null. It is
	// the check restart, start and the stale-agent report share.
	EnvironmentError *string `json:"environment_error"`

	// Appearance is the agent's resolved emoji and color; absent when
	// neither is set (FeatureAgentAppearance).
	Appearance *Appearance `json:"appearance,omitempty"`

	// Tasks are the agent's advertised tasks (FeatureAgentProgress), oldest
	// run first; omitted when it has none.
	Tasks []AgentTask `json:"tasks,omitempty"`

	// Brief is the agent's own "where was I" summary (FeatureAgentBrief);
	// absent when it has none, when briefs are off on this machine, and for
	// a reader that may not see conversation-derived text (WithoutContent).
	Brief *brief.Brief `json:"brief,omitempty"`
}

// Appearance is an agent's resolved emoji and color, each with where it came
// from: AppearanceSourceManual or AppearanceRuleSource(i). An unset value and
// its source are both omitted.
type Appearance struct {
	Emoji       string `json:"emoji,omitempty"`
	Color       string `json:"color,omitempty"`
	EmojiSource string `json:"emoji_source,omitempty"`
	ColorSource string `json:"color_source,omitempty"`
}

// AppearanceSourceManual marks a value set by hand on the agent.
const AppearanceSourceManual = "manual"

// AppearanceRuleSource marks a value from appearance_rules[i] (0-based).
func AppearanceRuleSource(i int) string { return "rule:" + strconv.Itoa(i) }

// Environment names have no harness: an environment is a bare env map.

// Environment is one configured named environment. Names only: its variables
// can hold credentials and never cross the API.
type Environment struct {
	Name string `json:"name"`
	// Source and Invalid are set on a follower only (follow-lead): where
	// the entry comes from ("lead", "local", "local-override-lead") and, for
	// a lead entry unusable on this host, why.
	Source  string `json:"source,omitempty"`
	Invalid string `json:"invalid,omitempty"`
}

// Template is a configured agent template as a spawn picker needs it. Its
// env map is deliberately absent, as in /api/template/list.
type Template struct {
	Name         string   `json:"name"`
	Harness      string   `json:"harness,omitempty"`
	Model        string   `json:"model,omitempty"`
	Environments []string `json:"environments"`
	// Source and Invalid: see Environment.
	Source  string `json:"source,omitempty"`
	Invalid string `json:"invalid,omitempty"`
}

// BridgeState is whether a claude agent's mod bridge is connected.
type BridgeState string

const (
	BridgeConnected BridgeState = "connected"
	BridgeAbsent    BridgeState = "absent"
)

// Outstanding counts what an agent still has running: leo dispatches it
// called, native background subagents and background tasks (Bash
// run_in_background, Monitor, ...) its last turn left behind. While any is
// non-zero after a turn completes, the agent's attention stays working
// (B-051). Tasks is omitted at zero, so agents without any read as before.
type Outstanding struct {
	Dispatches int `json:"dispatches"`
	Subagents  int `json:"subagents"`
	Tasks      int `json:"tasks,omitempty"`
}

// UsageTotals is accumulated tokens and cost over some span.
type UsageTotals struct {
	Tokens  int64   `json:"tokens"`
	CostUSD float64 `json:"cost_usd"`
	// CostUnknown marks a harness that reports no cost (codex): cost_usd is
	// then omitted from the wire rather than shown as a misleading 0. It must
	// stay a comparable value type.
	CostUnknown bool `json:"-"`
}

// MarshalJSON omits cost_usd when the harness reports none.
func (u UsageTotals) MarshalJSON() ([]byte, error) {
	if u.CostUnknown {
		return json.Marshal(struct {
			Tokens int64 `json:"tokens"`
		}{u.Tokens})
	}
	return json.Marshal(struct {
		Tokens  int64   `json:"tokens"`
		CostUSD float64 `json:"cost_usd"`
	}{u.Tokens, u.CostUSD})
}

// ContextUsage is how full the model's context window is.
//
// It is compared with == and shallow-copied (cloneOf): every field must be a
// comparable value type.
type ContextUsage struct {
	Tokens  int64   `json:"tokens"`
	Window  int64   `json:"window"`
	Percent float64 `json:"percent"`
	// Breakdown is the token estimate per category (used rows of the host's
	// /context summary); omitted until the harness reports one.
	Breakdown ContextBreakdown `json:"breakdown,omitzero"`
	// CompactAt is the auto-compact threshold as a fraction of Window;
	// omitted when auto-compact is off or unknown.
	CompactAt float64 `json:"compact_at,omitzero"`
}

// ContextBreakdown is the context's token estimate per category.
type ContextBreakdown struct {
	System   int64 `json:"system"`
	Tools    int64 `json:"tools"`
	MCP      int64 `json:"mcp"`
	Memory   int64 `json:"memory"`
	Messages int64 `json:"messages"`
}

// RateLimitKind names one of an account's usage limit windows.
type RateLimitKind string

const (
	RateLimitFiveHour RateLimitKind = "five_hour"
	RateLimitSevenDay RateLimitKind = "seven_day"
)

// RateLimit is one account limit window's use. Raw values only; the consumer
// formats them.
type RateLimit struct {
	Kind        RateLimitKind `json:"kind"`
	PercentUsed float64       `json:"percent_used"`
	// ResetsAt is omitted when the host gave no usable reset time.
	ResetsAt time.Time `json:"resets_at,omitzero"`
}

// GitStats is the agent workspace's uncommitted change size
// (git diff HEAD --shortstat).
type GitStats struct {
	Added   int64 `json:"added"`
	Removed int64 `json:"removed"`
}

// AgentUsage is a bridged agent's usage. Session resets when SessionID
// changes; Incarnation resets when the agent respawns. Every field after
// Context is optional: a harness that cannot report one omits it.
type AgentUsage struct {
	SessionID   string        `json:"session_id"`
	Session     UsageTotals   `json:"session"`
	Incarnation UsageTotals   `json:"incarnation"`
	Context     *ContextUsage `json:"context,omitempty"`
	// Model and Effort are what the harness observed; Agent.Model stays the
	// configured model.
	Model      string      `json:"model,omitempty"`
	Effort     string      `json:"effort,omitempty"`
	RateLimits []RateLimit `json:"rate_limits,omitempty"`
	Git        *GitStats   `json:"git,omitempty"`
}

// DispatchLinger is how long a finished dispatch stays in
// Snapshot.Dispatches after it ends.
const DispatchLinger = 60 * time.Second

// Dispatch is one leo subagent dispatch. Status uses the dispatch store's
// own vocabulary; ParentDispatchID is set when the caller is itself a
// dispatch.
type Dispatch struct {
	ID             string `json:"id"`
	Name           string `json:"name,omitempty"`
	Role           string `json:"role,omitempty"`
	Template       string `json:"template,omitempty"`
	Model          string `json:"model,omitempty"`
	Effort         string `json:"effort,omitempty"`
	ObservedEffort string `json:"observed_effort,omitempty"`
	// Environments are the dispatch's effective environment names (never
	// values); EnvironmentsSource is where its inherited layer came from:
	// "inherited" (caller or parent dispatch), "override", or "template".
	Environments       []string `json:"environments,omitempty"`
	EnvironmentsSource string   `json:"environments_source,omitempty"`
	Status             string   `json:"status"`
	Stalled            bool     `json:"stalled"`
	// Pending summarizes the background work a waiting dispatch is paused
	// on, e.g. "1 shell · 1 monitor"; empty otherwise.
	Pending          string     `json:"pending,omitempty"`
	CallerAgent      string     `json:"caller_agent,omitempty"`
	ParentDispatchID string     `json:"parent_dispatch_id,omitempty"`
	StartedAt        time.Time  `json:"started_at"`
	EndedAt          *time.Time `json:"ended_at,omitempty"`
	// AdoptedAt is when a restarted daemon took the dispatch over, its pane
	// having survived the restart; absent for one never adopted.
	AdoptedAt *time.Time `json:"adopted_at,omitempty"`
	// Attachable is true while `leo dispatch attach <id>` can show the
	// dispatch: an interactive dispatch whose TUI is alone in its own tmux
	// window. TmuxTarget is its tmux pane id (%N) on Leo's tmux server,
	// reported whenever the dispatch has a pane, attachable or not.
	Attachable bool   `json:"attachable"`
	TmuxTarget string `json:"tmux_target,omitempty"`
	// Resumable is true for a closed interactive dispatch whose pane closed
	// once its result was delivered: a follow-up (leo_send_dispatch) reopens
	// its session in the same cwd or worktree.
	Resumable bool    `json:"resumable,omitempty"`
	TokensIn  int64   `json:"tokens_in"`
	TokensOut int64   `json:"tokens_out"`
	CostUSD   float64 `json:"cost_usd"`
}

// ActionKind names the provenance of an Action's detail, so consumers can tell how much
// to trust it. Only ActionKindPane exists today; the field exists so a future structured
// source can be added without changing the shape.
//
// Consumers must treat an unrecognized kind as displayable: fall back to showing Detail
// as plain text rather than dropping the action, so adding a kind never blanks out an
// older consumer's display.
type ActionKind string

const (
	// ActionKindPane marks detail scraped from the agent's tmux pane.
	ActionKindPane ActionKind = "pane"
	// ActionKindTool marks detail from the claude mod bridge: the running
	// tool's one-field summary, clamped by ClampDetail.
	ActionKindTool ActionKind = "tool"
)

// Action is a best-effort hint at what an agent is doing right now.
//
// Detail is whatever the harness happened to be rendering, sanitized and truncated. It is
// display text for humans: never parse it, never branch on it, and always escape it
// before rendering — it originates from arbitrary program output.
type Action struct {
	Kind   ActionKind `json:"kind"`
	Detail string     `json:"detail"`
}

// WithoutDetail returns a with its Detail dropped (Kind stays); the receiver
// is not modified, and nil stays nil.
func (a *Action) WithoutDetail() *Action {
	if a == nil || a.Detail == "" {
		return a
	}
	out := *a
	out.Detail = ""
	return &out
}

// MaxActionDetail is the character budget for Action.Detail after sanitizing.
const MaxActionDetail = 120

// MaxTurnPreview is the character budget for a turn-completed preview.
const MaxTurnPreview = 280

// Task is a configured scheduled task.
type Task struct {
	Name      string     `json:"name"`
	Schedule  string     `json:"schedule,omitempty"`
	Timezone  string     `json:"timezone,omitempty"`
	Enabled   bool       `json:"enabled"`
	Runtime   string     `json:"runtime,omitempty"`
	Template  string     `json:"template,omitempty"`
	Workspace string     `json:"workspace,omitempty"`
	Model     string     `json:"model,omitempty"`
	Harness   string     `json:"harness,omitempty"`
	LastRunAt *time.Time `json:"last_run_at,omitempty"`
	NextRunAt *time.Time `json:"next_run_at,omitempty"`
}

// RunStatus is the outcome of a single task firing.
type RunStatus string

const (
	RunRunning   RunStatus = "running"
	RunSucceeded RunStatus = "succeeded"
	RunFailed    RunStatus = "failed"
)

// TaskRun is one firing of a task.
//
// Workspace, Model, and Harness are denormalized onto the run rather than left as a join
// through Snapshot.Tasks: the producer already holds the values it resolved for this
// firing, and the join is not reliably available to a consumer — a task can be renamed or
// deleted while a run is in flight, and a task_run_* event can arrive before the consumer
// has ever fetched a snapshot.
type TaskRun struct {
	ID         string     `json:"id"`
	Task       string     `json:"task"`
	Status     RunStatus  `json:"status"`
	StartedAt  time.Time  `json:"started_at"`
	EndedAt    *time.Time `json:"ended_at,omitempty"`
	DurationMS *int64     `json:"duration_ms,omitempty"`
	Error      string     `json:"error,omitempty"`
	Workspace  string     `json:"workspace,omitempty"`
	Model      string     `json:"model,omitempty"`
	Harness    string     `json:"harness,omitempty"`
}

// ClampRunFields truncates run's untrusted string fields (ID, Task,
// Workspace, Model, Harness, Error) to their respective Max*Len caps,
// returning a copy. It is the daemon's POST /observe/task-run handler's
// only line of defense against a producer that sends a field far larger
// than any legitimate value could be — see the Max* constants' doc comment.
func ClampRunFields(run TaskRun) TaskRun {
	run.ID = truncateRunes(run.ID, MaxObserveRunIDLen)
	run.Task = truncateRunes(run.Task, MaxObserveRunTaskLen)
	run.Workspace = truncateRunes(run.Workspace, MaxObserveRunWorkspaceLen)
	run.Model = truncateRunes(run.Model, MaxObserveRunModelLen)
	run.Harness = truncateRunes(run.Harness, MaxObserveRunHarnessLen)
	run.Error = truncateRunes(run.Error, MaxObserveRunErrorLen)
	return run
}

// MaxRecentRuns caps Snapshot.RecentRuns, newest first.
const MaxRecentRuns = 50

// Field length caps enforced by the daemon's POST /observe/task-run handler
// before a task-run event from a `leo run` subprocess is recorded and
// rebroadcast. Unlike every other field in this package, these values
// originate from an external process over IPC rather than from Leo's own
// in-process producers, so they get the same untrusted-input discipline
// Action.Detail already has (see MaxActionDetail): a misbehaving or
// malicious producer must not be able to inflate what RunLog retains or what
// every SSE subscriber receives.
const (
	MaxObserveRunIDLen        = 200
	MaxObserveRunTaskLen      = 200
	MaxObserveRunWorkspaceLen = 1024
	MaxObserveRunModelLen     = 200
	MaxObserveRunHarnessLen   = 200
	MaxObserveRunErrorLen     = 4096
)

// AgentActivity is the tracker's per-agent reading, keyed by agent name.
type AgentActivity struct {
	Activity       Activity
	LastActivityAt time.Time
	CurrentAction  *Action
}

// ActivityProvider is the seam between the activity tracker, which owns the sampling
// loop, and the HTTP layer, which only reads. Implementations must be safe for concurrent
// use and must return a copy the caller may retain.
type ActivityProvider interface {
	// Activities returns the latest reading for every agent the tracker knows about.
	// Agents absent from the map have no measurement; treat them as ActivityUnknown.
	Activities() map[string]AgentActivity
}

// BridgeAgentState is the bridge feed's projection for one agent, merged
// into its Agent row. Zero fields mean the feed has no reading for them.
type BridgeAgentState struct {
	Bridge    BridgeState
	Usage     *AgentUsage
	Subagents int
	// Reason is set while the agent is blocked on the user.
	Reason *AttentionReason
	// CurrentAction is the main loop's running tool (kind "tool"); nil
	// between tool calls.
	CurrentAction *Action
}

// DispatchSnapshotter is the attention store's seam onto outstanding
// dispatch counts, keyed by each caller's bridge key (never its mutable
// name). Each snapshot carries a generation that increases in the order the
// snapshots read the dispatch store, so a consumer can refuse one older
// than what it already applied. Implementations must be safe for
// concurrent use.
type DispatchSnapshotter interface {
	DispatchSnapshot() (gen uint64, counts map[string]int)
}

// DispatchCounter is the seam the bridge feed and the snapshot read
// outstanding leo dispatches through (the dispatch store provides it).
// Implementations must be safe for concurrent use.
type DispatchCounter interface {
	// OutstandingDispatches returns each caller agent's count of non-terminal dispatches, keyed by agent name.
	OutstandingDispatches() map[string]int
}
