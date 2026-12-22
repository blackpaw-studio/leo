package observe

import (
	"time"

	"github.com/blackpaw-studio/leo/internal/brief"
)

// EventType is the SSE event name. Consumers must ignore types they do not recognize, so
// new types can be added without breaking them.
type EventType string

const (
	// EventHello opens every stream, carrying the sequence number the stream starts from.
	EventHello EventType = "hello"
	// EventAgentSpawned announces an agent that did not exist before, with its full state.
	EventAgentSpawned EventType = "agent_spawned"
	// EventAgentStateChanged reports a lifecycle transition, including suspend and resume.
	EventAgentStateChanged EventType = "agent_state_changed"
	// EventAgentActivity reports a change in working/idle state or current action.
	EventAgentActivity EventType = "agent_activity"
	// EventAgentStopped announces an agent leaving supervision.
	EventAgentStopped EventType = "agent_stopped"
	// EventTaskRunStarted announces a task firing.
	EventTaskRunStarted EventType = "task_run_started"
	// EventTaskRunSucceeded announces a task firing that finished cleanly.
	EventTaskRunSucceeded EventType = "task_run_succeeded"
	// EventTaskRunFailed announces a task firing that errored, timed out, or was killed.
	EventTaskRunFailed EventType = "task_run_failed"
	// EventAgentMessage announces one agent-to-agent message being routed, as a pair of
	// names only. Never carries the message body.
	EventAgentMessage EventType = "agent_message"
	// EventAgentTurnStarted announces a bridged agent beginning a turn.
	EventAgentTurnStarted EventType = "agent_turn_started"
	// EventAgentTurnCompleted announces a bridged agent's turn ending, with
	// a clamped preview of its final message and the turn's usage.
	EventAgentTurnCompleted EventType = "agent_turn_completed"
	// EventAgentSessionEnded announces a bridged agent's Claude session ending.
	EventAgentSessionEnded EventType = "agent_session_ended"
	// EventAgentCompaction reports one phase of a conversation compaction.
	EventAgentCompaction EventType = "agent_compaction"
	// EventAgentUsage reports a usage change outside a turn completion.
	EventAgentUsage EventType = "agent_usage"
	// EventDispatchChanged carries a dispatch's full record whenever it
	// changes; a terminal Status marks the end.
	EventDispatchChanged EventType = "dispatch_changed"
	// EventDispatchRemoved announces that a finished dispatch has left
	// Snapshot.Dispatches: its DispatchLinger expired (or its record is gone).
	EventDispatchRemoved EventType = "dispatch_removed"
	// EventAgentAppearanceChanged carries an agent's newly resolved
	// appearance (null when nothing is set) after a manual set, a rules or
	// config change, an environments or template change, or a rename.
	EventAgentAppearanceChanged EventType = "agent_appearance_changed"
	// EventAgentTaskChanged carries one advertised task's whole current
	// record, or null once it is gone (FeatureAgentProgress).
	EventAgentTaskChanged EventType = "agent_task_changed"
	// EventAgentBrief carries an agent's whole current brief, or null once it
	// is cleared (FeatureAgentBrief). Operator-class readers only.
	EventAgentBrief EventType = "agent_brief"
	// EventBriefConfigChanged reports brief.enabled flipping at a config
	// reload (FeatureAgentBrief). Its payload carries no brief text.
	EventBriefConfigChanged EventType = "brief_config_changed"
	// EventSidebarLayoutChanged carries the machine's whole sidebar layout
	// after every stored change: a PUT, an agent removal or an agent rename
	// (FeatureSidebarLayout). Consumers drop an event whose rev is not newer
	// than the one they hold.
	EventSidebarLayoutChanged EventType = "sidebar_layout_changed"
	// EventAgentTurnsChanged says an agent's recorded turns changed: one
	// started or ended, or was undone or redone. Sent only once the change can
	// be read back (FeatureTurnSnapshots).
	EventAgentTurnsChanged EventType = "agent_turns_changed"
)

// Features are the optional capabilities this daemon's API offers,
// advertised on the hello so a client can tell a field that is empty from
// one this daemon never sends.
const (
	FeatureBridgeTurns     = "bridge_turns"
	FeatureAttentionReason = "attention_reason"
	FeatureDispatchTree    = "dispatch_tree"
	FeatureAgentUsage      = "agent_usage"
	FeatureAgentControl    = "agent_control"
	FeatureDispatchAttach  = "dispatch_attach"
	FeatureDispatchRemoved = "dispatch_removed"
	FeatureStateSeq        = "state_seq"
	// FeatureAttachDispatchPlacement: `leo agent attach --dispatch-placement`
	// steers where dispatch viewers open for the attached client.
	FeatureAttachDispatchPlacement = "attach_dispatch_placement"
	// FeatureDispatchPlacementLive: live interactive dispatch viewers follow
	// their caller session's effective placement as clients attach and
	// detach, moving between the caller's session and leo-dispatch (the
	// `background` viewer_kind).
	FeatureDispatchPlacementLive = "dispatch_placement_live"
	// FeatureAgentEnvironments: agents carry environments /
	// environments_source / environment_error, agent_state_changed may carry
	// environments, and the environment routes exist (names only, never
	// values).
	FeatureAgentEnvironments = "agent_environments"
	// FeatureChatQuestions: an AskUserQuestion reaches Leo Chat as one
	// "questions" input card, answered with an answers map and dismissable.
	FeatureChatQuestions = "chat.questions"
	// FeatureMachineStats: `GET /machine` (socket) and `GET /api/v1/machine`
	// report whole-machine CPU, memory and disk usage.
	FeatureMachineStats = "machine_stats"
	// FeatureConfigAPI: the JSON config API (docs/configuration/config-api.md)
	// — schema, revision-gated resource writes, delegation, ops — on the
	// socket and under /api/v1.
	FeatureConfigAPI = "config_api"
	// FeatureAgentStatusRestoring: an agent's status may be "restoring" while
	// the daemon is still restoring agents at boot. A client without this
	// capability never sees the value; one that doesn't know it must treat an
	// unknown status as "stopped".
	FeatureAgentStatusRestoring = "agent_status_restoring"
	// FeatureClientTools: connected apps can declare tools for agents through
	// the client-tools relay (`?client_tools=1` provider streams and
	// /api/v1/client-tools; docs/configuration/client-tools.md).
	FeatureClientTools = "client_tools"
	// FeatureAgentAppearance: agents may carry appearance (an emoji and a
	// palette color with their sources), agent_appearance_changed is
	// published, and the appearance routes exist
	// (docs/configuration/appearance.md).
	FeatureAgentAppearance = "agent_appearance"
	// FeatureAgentMove: `POST /api/agent/{name}/move` starts a move or copy,
	// `GET /api/agent/moves/{id}` polls the job, and an agent moved away
	// carries moved_to and moved_at (docs/configuration/agent-move.md).
	FeatureAgentMove = "agent_move"
	// FeatureAgentMoveFreshSession: a move or copy request may set
	// fresh_session, which skips the transcript check and starts the
	// destination in a new session. A missing transcript is refused up
	// front with 409 session_missing.
	FeatureAgentMoveFreshSession = "agent_move_fresh_session"
	// FeatureAgentProgress: agents advertise task progress (leo_progress,
	// `leo progress`); /state agent rows carry tasks and agent_task_changed
	// events follow them.
	FeatureAgentProgress = "agent_progress"
	// FeatureAgentShell: `leo [--host H] agent shell [--] <name>` opens a
	// login shell in the agent's workspace on this machine over a PTY and
	// exits with the shell's status; it refuses unknown and moved agents.
	FeatureAgentShell = "agent_shell"
	// FeatureAgentSeen: per-agent last-seen stamps shared across the user's
	// apps (`PUT /api/v1/agents/{name}/seen`, `PUT`/`GET /api/v1/agents/seen`),
	// announced by agent_seen events, and agent attention carries `at`
	// (docs/configuration/chat.md).
	FeatureAgentSeen = "agent_seen"
	// FeatureChatOpenAsks: `GET /api/v1/chat/asks?state=open` lists every open
	// ask and permission message on the host.
	FeatureChatOpenAsks = "chat.open_asks"
	// FeatureAttentionTurnFailed: a turn that fails (a StopFailure hook) moves
	// the agent to `errored` with the error text in attention.preview. Such an
	// errored is recoverable: the agent is alive and the next prompt clears it.
	// An errored without a preview is a harness exit or failed relaunch.
	FeatureAttentionTurnFailed = "attention.turn_failed"
	// FeatureAgentBrief: agents may keep a brief (leo_brief), shown as `brief`
	// on /state agent rows and announced by agent_brief events, switched per
	// machine by `brief.enabled` (GET/PUT /config/brief). Advertised whether
	// the switch is on or off; with it off the wire carries no briefs. Only
	// operator, device and SSO readers see brief text
	// (docs/configuration/agent-brief.md).
	FeatureAgentBrief = "agent_brief"
	// FeatureSidebarLayout: the machine stores the user's sidebar sections
	// (`GET`/`PUT /api/v1/sidebar/layout`) and announces every change with a
	// sidebar_layout_changed event carrying the whole layout
	// (docs/specs/2026-12-01-sidebar-layout.md).
	FeatureSidebarLayout = "sidebar_layout"
	// FeatureSectionRules: an appearance rule may set `section` (GET/PUT
	// /appearance/rules), which files an agent into that sidebar section once,
	// when it is created, and `POST /api/v1/sidebar/layout/apply-rules` files
	// the existing ungrouped agents the same way
	// (docs/configuration/appearance.md).
	FeatureSectionRules = "section_rules"
	// FeaturePresence: `PUT /api/v1/presence`, `DELETE /api/v1/presence/{id}`
	// and `GET /api/v1/presence` (socket and web). A Mac that is at the
	// keyboard claims presence with a TTL heartbeat, and the daemon drops its
	// iOS pushes while any claim is live (docs/configuration/presence.md).
	FeaturePresence = "presence"

	// FeatureSidebarHideStopped: sidebar_layout sections carry an optional
	// `hide_stopped` boolean (always emitted, false included) that GET returns
	// and PUT accepts; a PUT that omits it keeps the stored value.
	FeatureSidebarHideStopped = "sidebar_hide_stopped"

	// FeatureTurnSnapshots: `GET /api/v1/agents/{name}/turns` lists what an
	// agent's recent turns changed in its git workspace, with diff, undo and
	// redo beside it, and agent_turns_changed says when to refetch
	// (docs/configuration/turn-snapshots.md).
	FeatureTurnSnapshots = "turn_snapshots"
)

// Features returns the hello's features list, a fresh copy each call.
func Features() []string {
	return []string{FeatureBridgeTurns, FeatureAttentionReason, FeatureDispatchTree, FeatureAgentUsage, FeatureAgentControl, FeatureDispatchAttach, FeatureDispatchRemoved, FeatureStateSeq, FeatureAttachDispatchPlacement, FeatureDispatchPlacementLive, FeatureAgentEnvironments, FeatureChatQuestions, FeatureMachineStats, FeatureConfigAPI, FeatureAgentStatusRestoring, FeatureClientTools, FeatureAgentAppearance, FeatureAgentMove, FeatureAgentMoveFreshSession, FeatureAgentProgress, FeatureAgentShell, FeatureAgentSeen, FeatureChatOpenAsks, FeatureAttentionTurnFailed, FeatureAgentBrief, FeatureSidebarLayout, FeatureSectionRules, FeaturePresence, FeatureSidebarHideStopped, FeatureTurnSnapshots}
}

// ActivityMinInterval is the most often agent_activity is published per
// agent (the trailing edge always is), and the most often the mod sends an
// activity report.
const ActivityMinInterval = time.Second

// Meta is the sequence number and timestamp carried by every event payload. The bus
// stamps it at publish time; producers leave it zero.
//
// Seq is monotonic within one daemon lifetime and exists so a consumer can detect that it
// missed events. No history is retained, so the response to a gap is to refetch the
// snapshot, not to request a replay.
type Meta struct {
	Seq uint64    `json:"seq"`
	At  time.Time `json:"at"`
}

// Payload is one event's body. Implementations embed Meta, which supplies stamp.
//
// Because stamp has a pointer receiver, only the *pointer* to a payload satisfies this
// interface: publish &AgentActivityPayload{...}, never AgentActivityPayload{...}. That is
// deliberate — the bus stamps the payload in place, so it must not receive a copy.
type Payload interface {
	stamp(seq uint64, at time.Time)
}

func (m *Meta) stamp(seq uint64, at time.Time) {
	m.Seq = seq
	m.At = at
}

// Event pairs a payload with the SSE event name it is published under.
type Event struct {
	Type    EventType
	Payload Payload
}

// HelloPayload opens a stream so a consumer can tell whether the snapshot it already
// fetched predates the events it is about to receive.
type HelloPayload struct {
	Meta
	Version    int       `json:"version"`
	ServerTime time.Time `json:"server_time"`
	// BootID is random per daemon process. Attention revisions restart with
	// the daemon, so a consumer that sees BootID change must re-baseline.
	BootID string `json:"boot_id"`
	// Features lists the optional capabilities this daemon offers (see
	// Features). Consumers ignore names they do not recognise.
	Features []string `json:"features"`
	// ClientID names a provider stream (`?client_tools=1`) to the relay; it is
	// absent on every other stream.
	ClientID string `json:"client_id,omitempty"`
}

// AgentSpawnedPayload carries the whole agent, since the consumer has never seen it.
type AgentSpawnedPayload struct {
	Meta
	Agent Agent `json:"agent"`
}

// AgentStateChangedPayload reports lifecycle movement. Resume arrives here as
// a new Status rather than as a distinct event type, so consumers branch on Status alone.
type AgentStateChangedPayload struct {
	Meta
	Agent    string `json:"agent"`
	Status   Status `json:"status"`
	Restarts int    `json:"restarts"`
	// WakeOnMessage mirrors Agent.WakeOnMessage: only meaningful when Status
	// is StatusStopped, always present, always set alongside Status via
	// AgentDormancy so the two can never disagree.
	WakeOnMessage bool `json:"wake_on_message"`
}

// AgentEnvironmentsChangedPayload is the agent_state_changed an environments
// change (set-environment) publishes. It carries AgentStateChangedPayload's
// fields plus the agent's new environments, every one always present on the
// wire: environments is [] when the effective list is empty, and
// environment_error is an explicit null when the list resolves. Plain
// lifecycle state changes carry none of the three, so their absence means
// "unchanged", and their presence here means exactly what they say.
type AgentEnvironmentsChangedPayload struct {
	Meta
	Agent         string `json:"agent"`
	Status        Status `json:"status"`
	Restarts      int    `json:"restarts"`
	WakeOnMessage bool   `json:"wake_on_message"`
	// Environments is the new effective ordered names (never nil).
	Environments []string `json:"environments"`
	// EnvironmentsSource is "override" or "default".
	EnvironmentsSource string `json:"environments_source"`
	// EnvironmentError is non-nil when a name no longer resolves.
	EnvironmentError *string `json:"environment_error"`
}

// AgentAppearanceChangedPayload carries one agent's resolved appearance;
// Appearance is null (never absent) when neither value is set.
type AgentAppearanceChangedPayload struct {
	Meta
	Agent      string      `json:"agent"`
	Appearance *Appearance `json:"appearance"`
}

// AgentBriefPayload carries one agent's whole current brief; Brief is null
// (never absent) once cleared.
type AgentBriefPayload struct {
	Meta
	Agent string       `json:"agent"`
	Brief *brief.Brief `json:"brief"`
}

// SidebarSection is one named group of agents in a machine's sidebar layout,
// as stored and as sent on the wire. Density is "rows" or "tiles"; Agents is
// the member names in manual display order (never null). Sort is how the
// apps order the members: "manual" (Agents order), "name", "activity",
// "status" or "created"; sorting never rewrites Agents. Style is a
// presentation token ("" or [a-z][a-z0-9-]{0,23}); it is always emitted, and
// "" means the apps' default for Density. HideStopped asks the apps to leave
// stopped agents out of the section; it is always emitted, and a PUT that
// omits it keeps the stored value.
type SidebarSection struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Density string   `json:"density"`
	Agents  []string `json:"agents"`
	Sort    string   `json:"sort"`
	Style   string   `json:"style"`

	HideStopped bool `json:"hide_stopped"`
}

// SidebarLayoutChangedPayload carries the whole layout at revision Rev, so a
// consumer never needs a refetch.
type SidebarLayoutChangedPayload struct {
	Meta
	Rev      int              `json:"rev"`
	Sections []SidebarSection `json:"sections"`
}

// BriefConfigChangedPayload reports the machine's brief switch after a
// config reload changed it.
type BriefConfigChangedPayload struct {
	Meta
	Enabled bool `json:"enabled"`
}

// AgentTaskChangedPayload carries one task's whole current record. Task is
// null (never absent) when the task is gone: expired, dismissed, dropped by
// a bound, or its agent stopped.
type AgentTaskChangedPayload struct {
	Meta
	Agent string     `json:"agent"`
	ID    string     `json:"id"`
	Task  *AgentTask `json:"task"`
}

// AgentActivityPayload reports the tracker's latest reading for one agent.
type AgentActivityPayload struct {
	Meta
	Agent         string   `json:"agent"`
	Activity      Activity `json:"activity"`
	CurrentAction *Action  `json:"current_action"`
	// Attention is absent when the agent has no attention source (e.g. a
	// harness without hook plumbing). See AttentionStore.
	Attention *AgentAttention `json:"attention,omitempty"`
}

// WithoutContent returns the payload with its conversation-derived text
// removed (see Agent.WithoutContent); the receiver is not modified.
func (p AgentActivityPayload) WithoutContent() AgentActivityPayload {
	p.CurrentAction = p.CurrentAction.WithoutDetail()
	p.Attention = p.Attention.WithoutReasonContent()
	return p
}

// WithoutContent returns the payload with the task's title and status
// removed; the receiver is not modified.
func (p AgentTaskChangedPayload) WithoutContent() AgentTaskChangedPayload {
	if p.Task != nil {
		t := p.Task.WithoutText()
		p.Task = &t
	}
	return p
}

// AgentStoppedPayload announces an agent leaving supervision.
type AgentStoppedPayload struct {
	Meta
	Agent string `json:"agent"`
	// WakeOnMessage is true only when this stop is a dormancy transition an
	// inbound message may reverse (an idle sweep, or a manual stop with
	// wake-on-message requested); false for a transient kill ahead of an
	// immediate respawn (Reset, Restart, template switch) or a permanent
	// departure (Delete, rename). Always present, matching Agent.WakeOnMessage
	// and AgentStateChangedPayload.WakeOnMessage's never-disagree contract.
	WakeOnMessage bool `json:"wake_on_message"`
}

// TaskRunPayload carries a task firing. It serves the started, succeeded, and failed
// event types; the Run's own Status distinguishes them.
type TaskRunPayload struct {
	Meta
	Run TaskRun `json:"run"`
}

// AgentMessagePayload reports that one agent messaged another: the pair, and nothing
// else. There is deliberately no field for the message body, and none may be added — a
// consumer of this stream is told THAT two agents are talking, never what about.
//
// From is empty when the sender is not an agent (a human messaging from the web UI);
// leo does not invent a sender. Consumers wanting agent-to-agent activity should require
// both names.
//
// From is self-asserted by the calling agent and is not an authenticated identity. It is
// fine for display; it must not be used for authorization or attribution.
type AgentMessagePayload struct {
	Meta
	From string `json:"from,omitempty"`
	To   string `json:"to"`
}

// TurnOutcome is how a bridged agent's turn ended.
type TurnOutcome string

const (
	TurnCompleted TurnOutcome = "completed"
	TurnAborted   TurnOutcome = "aborted"
)

// TurnTokens is one turn's own token counts.
type TurnTokens struct {
	Input         int64 `json:"input"`
	Output        int64 `json:"output"`
	CacheRead     int64 `json:"cache_read"`
	CacheCreation int64 `json:"cache_creation"`
}

// AgentTurnStartedPayload announces a turn beginning. Never carries the prompt.
type AgentTurnStartedPayload struct {
	Meta
	Agent     string `json:"agent"`
	SessionID string `json:"session_id"`
}

// AgentTurnCompletedPayload announces a turn ending. Preview is the final
// message clamped by ClampPreview: display text, never parse it.
type AgentTurnCompletedPayload struct {
	Meta
	Agent     string        `json:"agent"`
	SessionID string        `json:"session_id"`
	Outcome   TurnOutcome   `json:"outcome"`
	Preview   string        `json:"preview"`
	Tokens    TurnTokens    `json:"tokens"`
	CostUSD   *float64      `json:"cost_usd,omitempty"`
	Context   *ContextUsage `json:"context,omitempty"`
}

// WithoutContent returns the payload without the turn's final message; the
// receiver is not modified.
func (p AgentTurnCompletedPayload) WithoutContent() AgentTurnCompletedPayload {
	p.Preview = ""
	return p
}

// AgentTurnsChangedPayload names the agent whose recorded turns changed; the
// consumer refetches them.
type AgentTurnsChangedPayload struct {
	Meta
	Agent string `json:"agent"`
}

// AgentSessionEndedPayload announces a Claude session ending. Reason is the
// mod's, clamped by ClampDetail.
type AgentSessionEndedPayload struct {
	Meta
	Agent     string `json:"agent"`
	SessionID string `json:"session_id"`
	Reason    string `json:"reason"`
}

// CompactionPhase is one step of a compaction.
type CompactionPhase string

const (
	CompactionStarted   CompactionPhase = "started"
	CompactionCompleted CompactionPhase = "completed"
	CompactionFailed    CompactionPhase = "failed"
)

// CompactionTrigger says who asked for a compaction.
type CompactionTrigger string

const (
	CompactionManual CompactionTrigger = "manual"
	CompactionAuto   CompactionTrigger = "auto"
)

// AgentCompactionPayload reports one compaction phase. ContextPercent is the
// context window fill when known.
type AgentCompactionPayload struct {
	Meta
	Agent          string            `json:"agent"`
	Phase          CompactionPhase   `json:"phase"`
	Trigger        CompactionTrigger `json:"trigger"`
	ContextPercent *float64          `json:"context_percent,omitempty"`
}

// AgentUsagePayload reports an agent's usage when it changes outside a turn
// completion (which already carries it).
type AgentUsagePayload struct {
	Meta
	Agent string     `json:"agent"`
	Usage AgentUsage `json:"usage"`
}

// DispatchChangedPayload carries a dispatch's whole current record.
type DispatchChangedPayload struct {
	Meta
	Dispatch Dispatch `json:"dispatch"`
}

// DispatchRemovedPayload names a dispatch that has left Snapshot.Dispatches.
// Consumers drop it; a later dispatch_changed would have to re-add it.
type DispatchRemovedPayload struct {
	Meta
	ID string `json:"id"`
}

// Publisher is the seam producers publish through — the supervisor for agent events, the
// task runner for run events. Narrowing to this interface keeps producers from depending
// on the whole bus, and makes them trivial to test with a recording fake.
type Publisher interface {
	Publish(ev Event)
}
