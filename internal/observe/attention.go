package observe

import (
	"slices"
	"sync"
	"time"
)

// AttentionState is an agent's semantic turn state, fed by harness hooks and
// supervisor lifecycle transitions — never by pane sampling.
type AttentionState string

const (
	AttentionWorking    AttentionState = "working"
	AttentionNeedsInput AttentionState = "needs_input"
	AttentionFinished   AttentionState = "finished"
	AttentionErrored    AttentionState = "errored"
	AttentionUnknown    AttentionState = "unknown"
)

// AgentAttention is the wire shape of an agent's attention. Revision is
// strictly increasing per agent within one daemon lifetime; consumers ignore
// a revision they have already seen or passed.
type AgentAttention struct {
	State    AttentionState `json:"state"`
	Revision uint64         `json:"revision"`
	// Reason says what a needs_input agent is waiting on; absent otherwise
	// or when the source cannot tell.
	Reason *AttentionReason `json:"reason,omitempty"`
	// Preview is the final assistant message of the turn that just finished,
	// clamped by ClampPreview, when the source supplied it with the
	// transition (the native Stop hook); absent otherwise.
	Preview string `json:"preview,omitempty"`
	// Outstanding explains a working state held after the turn completed
	// (B-051); absent when nothing is outstanding.
	Outstanding *Outstanding `json:"outstanding,omitempty"`
	// At is the daemon-clock time of the last state change (the transition
	// that produced this state, not a read); omitted when unknown.
	At time.Time `json:"at,omitzero"`
}

// WithoutReasonContent returns a with everything the agent said or asked
// dropped, for a reader that may not see another agent's conversation: the
// reason's Input and Detail (a permission prompt's command, an
// AskUserQuestion's text) and the Preview (the finished turn's final message,
// or a failed turn's error). Kind and Tool, the state, revision, Outstanding
// and the timestamps stay, so the reader still sees that the agent needs
// attention. The receiver and its reason are never modified (a stream's
// payload is shared by every subscriber); a nil attention, or one without
// such content, is returned as is.
func (a *AgentAttention) WithoutReasonContent() *AgentAttention {
	if a == nil {
		return nil
	}
	hasReason := a.Reason != nil && (a.Reason.Input != "" || a.Reason.Detail != "")
	if !hasReason && a.Preview == "" {
		return a
	}
	out := *a
	out.Preview = ""
	if hasReason {
		reason := *a.Reason
		reason.Input = ""
		reason.Detail = ""
		out.Reason = &reason
	}
	return &out
}

// turnFailedFallback is the summary of a failed turn whose hook gave no
// error text, so it stays distinguishable from a lifecycle errored.
const turnFailedFallback = "Turn failed"

// TurnFailed reports whether this errored attention is a turn that failed
// (a StopFailure hook, which carries an error summary in Preview) as opposed
// to a harness exit or failed relaunch, which carries none.
func (a AgentAttention) TurnFailed() bool {
	return a.State == AttentionErrored && a.Preview != ""
}

// AttentionReasonKind is what a needs_input agent is waiting on.
type AttentionReasonKind string

const (
	AttentionReasonPermission  AttentionReasonKind = "permission"
	AttentionReasonQuestion    AttentionReasonKind = "question"
	AttentionReasonElicitation AttentionReasonKind = "elicitation"
)

// AttentionReason details a needs_input state. Tool and Detail are
// mod-supplied display text, clamped by ClampAttentionReason.
type AttentionReason struct {
	Kind   AttentionReasonKind `json:"kind"`
	Tool   string              `json:"tool,omitempty"`
	Detail string              `json:"detail,omitempty"`
	// Input is, for a permission prompt, the most useful argument of the
	// call it asks about (the full Bash command, a file path), clamped to
	// MaxAttentionInput; Detail keeps its one-word summary. Absent when
	// there is none.
	Input string `json:"input,omitempty"`
}

// AttentionStore holds every agent's attention state. Each Set is a semantic
// transition: it bumps that agent's revision (even for a repeated state) and
// publishes an agent_activity event carrying the agent's latest activity
// reading. Revisions survive Remove so a re-created agent never replays an
// old revision. All methods are nil-safe no-ops, so an unwired store is
// indistinguishable from "no attention source".
type AttentionStore struct {
	mu        sync.Mutex
	states    map[string]AttentionState
	revisions map[string]uint64
	// tokens maps each live launch's attention token to its agent's current
	// name. Hooks address an agent only through its token, so a rename
	// follows the agent and a stopped launch's late hooks go nowhere.
	tokens map[string]string
	// tokenRetired, if set, is told of each token that stops routing, outside
	// mu (see SetTokenRetiredHook).
	tokenRetired func(token string)
	publisher    Publisher
	activity     ActivityProvider

	// bridge counts each bridged agent's running children by bridge key,
	// kept whether or not the agent is tracked yet. held marks a finished
	// deferred by them (B-051): the agent shows working until the count
	// reaches 0.
	bridge bridgeOutstanding
	held   map[string]bool
	// reasons holds what a needs_input agent is waiting on, when known.
	reasons map[string]AttentionReason
	// previews holds the preview riding a finished transition; it lives
	// only while the agent stays finished.
	previews map[string]string
	// ats holds the time of each agent's last state change; now is the
	// daemon clock (time.Now unless SetClock replaced it).
	ats map[string]time.Time
	now func() time.Time
	// dispatches is read for fresh dispatch counts whenever a turn
	// finishes, outside mu (see dispatchCounts). dispatchGen is the newest
	// snapshot generation applied; an older one arriving late is ignored.
	dispatches  DispatchSnapshotter
	dispatchGen uint64

	// Persistence (see EnablePersistence). lastToken is the newest token
	// registered for each agent, kept past UnregisterToken/UnregisterAgent so
	// a daemon shutdown still persists the launch a surviving session carries.
	// pending holds the previous lifetime's restorable records until an adopt
	// claims or rejects them. floor is the highest revision served before
	// this lifetime and ceiling the highest this one may have served.
	persist   *attentionPersister
	lastToken map[string]string
	pending   map[string]persistedAttention
	floor     uint64
	ceiling   uint64
}

// NewAttentionStore creates an empty store. publisher may be nil.
func NewAttentionStore(publisher Publisher) *AttentionStore {
	return &AttentionStore{
		states:    make(map[string]AttentionState),
		revisions: make(map[string]uint64),
		tokens:    make(map[string]string),
		lastToken: make(map[string]string),
		pending:   make(map[string]persistedAttention),
		publisher: publisher,

		bridge:  newBridgeOutstanding(),
		held:    make(map[string]bool),
		reasons: make(map[string]AttentionReason),

		previews: make(map[string]string),
		ats:      make(map[string]time.Time),
		now:      time.Now,
	}
}

// SetClock replaces the clock that stamps each transition's At; tests use it
// to pin time. A nil clock restores time.Now.
func (s *AttentionStore) SetClock(now func() time.Time) {
	if s == nil {
		return
	}
	if now == nil {
		now = time.Now
	}
	s.mu.Lock()
	s.now = now
	s.mu.Unlock()
}

// SetActivityProvider wires the tracker whose reading rides along on every
// published event. A setter rather than a constructor argument because the
// tracker itself is built with this store (WithAttention).
func (s *AttentionStore) SetActivityProvider(p ActivityProvider) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.activity = p
	s.mu.Unlock()
}

// Set records a transition for agent and returns the new attention.
func (s *AttentionStore) Set(agent string, state AttentionState) AgentAttention {
	if s == nil {
		return AgentAttention{}
	}
	gen, counts := s.dispatchCounts(state)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reconcileLocked(gen, counts, agent)
	return s.setLocked(agent, state)
}

// SetIfTracked is Set, but only for an agent that already has attention —
// lifecycle transitions (errored, stopped) must not invent a source for an
// agent whose harness reports none.
func (s *AttentionStore) SetIfTracked(agent string, state AttentionState) (AgentAttention, bool) {
	if s == nil {
		return AgentAttention{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.states[agent]; !ok {
		return AgentAttention{}, false
	}
	return s.setLocked(agent, state), true
}

// SetIfUntracked is Set, but only for an agent with no attention yet — a
// launch's initial state must not clobber a preset or a hook that already
// landed. ok=false means the agent was tracked and nothing changed.
func (s *AttentionStore) SetIfUntracked(agent string, state AttentionState) (AgentAttention, bool) {
	if s == nil {
		return AgentAttention{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.states[agent]; ok {
		return AgentAttention{}, false
	}
	return s.setLocked(agent, state), true
}

// setLocked records one transition. A finished while children are
// outstanding is held as working (B-051) until the last one ends; a new
// turn or a lifecycle transition drops the hold, but answering a prompt
// raised during it (needs_input → working) keeps it.
func (s *AttentionStore) setLocked(agent string, state AttentionState) AgentAttention {
	return s.setPreviewLocked(agent, state, "")
}

// setPreviewLocked is setLocked for a transition that may carry the finished
// turn's preview. The preview is kept only if the agent ends up finished.
func (s *AttentionStore) setPreviewLocked(agent string, state AttentionState, preview string) AgentAttention {
	att := s.applyPreviewLocked(agent, state, preview)
	s.publishLocked(agent, att)
	return att
}

// applyPreviewLocked is setPreviewLocked without publishing the transition.
func (s *AttentionStore) applyPreviewLocked(agent string, state AttentionState, preview string) AgentAttention {
	prev := s.states[agent]
	switch {
	case state == AttentionFinished && s.bridge.of(agent).total() > 0:
		s.held[agent] = true
		state = AttentionWorking
	case state == AttentionWorking && prev == AttentionNeedsInput:
	case state != AttentionNeedsInput:
		// A new turn or a lifecycle transition ends the hold, and with it
		// the background tasks the finished turn left running.
		delete(s.held, agent)
		s.bridge.clearTasks(agent)
	}
	if state != AttentionNeedsInput {
		delete(s.reasons, agent)
	}
	delete(s.previews, agent)
	if (state == AttentionFinished || state == AttentionErrored) && preview != "" {
		s.previews[agent] = ClampPreview(preview)
	}
	delete(s.pending, agent)
	s.nextRevisionLocked(agent)
	s.states[agent] = state
	s.ats[agent] = s.now().UTC()
	s.markDirtyLocked()
	return s.attentionLocked(agent)
}

// attentionLocked is agent's current wire attention; agent must be tracked.
func (s *AttentionStore) attentionLocked(agent string) AgentAttention {
	att := AgentAttention{State: s.states[agent], Revision: s.revisions[agent]}
	if r, ok := s.reasons[agent]; ok {
		att.Reason = &r
	}
	att.Preview = s.previews[agent]
	att.At = s.ats[agent]
	if o := s.bridge.of(agent); o.total() > 0 {
		att.Outstanding = &o
	}
	return att
}

// AdvanceBridge is SetIfTracked, for the agent whose bound launch on bridge
// key key is launch (see BindBridgeKey; a report from a launch retired
// since is dropped), for a source that may repeat what another already
// reported (the claude mod bridge alongside the harness hooks): a
// transition to the current state is skipped, as is a finished already
// held, and a working that repeats a held one only drops the hold (a new
// turn began). With from, it applies only from one of those states. The
// key is resolved and the transition applied atomically, so a rename
// cannot part a report from its agent. ok=false means nothing was
// published.
func (s *AttentionStore) AdvanceBridge(key, launch string, state AttentionState, from ...AttentionState) (AgentAttention, bool) {
	return s.advanceBridge(key, launch, state, taskReport{}, from)
}

// BeginBridgeTurn is AdvanceBridge to working for a turn.start: it also
// drops the background tasks the previous turn left, which the new turn
// (their wake-up, or a prompt) supersedes. The turn's own completion
// reports what is still running.
func (s *AttentionStore) BeginBridgeTurn(key, launch string) (AgentAttention, bool) {
	return s.advanceBridge(key, launch, AttentionWorking, taskReport{set: true}, nil)
}

// CompleteBridgeTurn is AdvanceBridge to finished for a turn.complete that
// left tasks background tasks running (the sum of its pending.tasks; wakeups
// never count). A finished with tasks is held as working like one with
// subagents or dispatches. tasks replaces the previous report: it is read
// per completion and never carried over.
func (s *AttentionStore) CompleteBridgeTurn(key, launch string, tasks int) (AgentAttention, bool) {
	return s.advanceBridge(key, launch, AttentionFinished, taskReport{set: true, n: tasks}, nil)
}

// ClearBridgeTasks drops launch's background tasks without a turn (the
// session ended), releasing a hold they were keeping.
func (s *AttentionStore) ClearBridgeTasks(key, launch string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	agent, bound := s.bridge.boundAgent(key, launch)
	if bound && s.bridge.setTasks(key, launch, 0) {
		s.outstandingChangedLocked(agent)
	}
}

// taskReport is a transition's accompanying background-task count, applied
// atomically with it; the zero value leaves the count alone.
type taskReport struct {
	set bool
	n   int
}

func (s *AttentionStore) advanceBridge(key, launch string, state AttentionState, tasks taskReport, from []AttentionState) (AgentAttention, bool) {
	if s == nil {
		return AgentAttention{}, false
	}
	gen, counts := s.dispatchCounts(state)
	s.mu.Lock()
	defer s.mu.Unlock()
	agent, bound := s.bridge.boundAgent(key, launch)
	if !bound {
		return AgentAttention{}, false
	}
	cur, tracked := s.states[agent]
	if !tracked || len(from) > 0 && !slices.Contains(from, cur) {
		return AgentAttention{}, false
	}
	s.reconcileLocked(gen, counts, agent)
	tasksChanged := tasks.set && s.bridge.setTasks(key, launch, tasks.n)
	att, published := s.advanceLocked(agent, state, cur)
	if !published && tasksChanged {
		// The state stands but what explains it changed.
		s.outstandingChangedLocked(agent)
	}
	return att, published
}

// advanceLocked applies AdvanceBridge's transition rules to a tracked
// agent currently in cur.
func (s *AttentionStore) advanceLocked(agent string, state, cur AttentionState) (AgentAttention, bool) {
	switch {
	case state == AttentionFinished && cur == AttentionErrored && s.previews[agent] != "":
		// The bridge reports the end of the turn a StopFailure hook already
		// failed: the failure (and its summary) stands. Only a new turn
		// (working) moves on.
		return AgentAttention{}, false
	case state == AttentionWorking && cur == AttentionWorking:
		delete(s.held, agent)
		s.bridge.clearTasks(agent)
		return AgentAttention{}, false
	case state == AttentionFinished && cur == AttentionWorking && s.bridge.of(agent).total() > 0:
		s.held[agent] = true
		return AgentAttention{}, false
	case state == AttentionFinished && cur == AttentionFinished && s.bridge.of(agent).Tasks > 0:
		// A completion that left tasks running holds even a finished agent.
	case state == cur:
		return AgentAttention{}, false
	}
	return s.setLocked(agent, state), true
}

// AdvanceBridgeNeedsInput moves the tracked agent whose bound launch on
// bridge key key is launch to needs_input with reason (clamped), unless it
// is already there for the same reason.
func (s *AttentionStore) AdvanceBridgeNeedsInput(key, launch string, reason AttentionReason) (AgentAttention, bool) {
	if s == nil {
		return AgentAttention{}, false
	}
	reason = ClampAttentionReason(reason)
	s.mu.Lock()
	defer s.mu.Unlock()
	agent, bound := s.bridge.boundAgent(key, launch)
	if !bound {
		return AgentAttention{}, false
	}
	cur, tracked := s.states[agent]
	if !tracked {
		return AgentAttention{}, false
	}
	if prev, ok := s.reasons[agent]; cur == AttentionNeedsInput && ok && prev == reason {
		return AgentAttention{}, false
	}
	s.reasons[agent] = reason
	return s.setLocked(agent, AttentionNeedsInput), true
}

// SetOutstandingSubagents records how many native background subagents
// launch, bound to bridge key key, has running. A change for its tracked
// agent publishes under a new revision; the last child ending releases a
// held finished. A launch not bound to key is ignored (see BindBridgeKey).
func (s *AttentionStore) SetOutstandingSubagents(key, launch string, n int) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.bridge.setSubagents(key, launch, n) {
		return
	}
	if agent, ok := s.bridge.agent(key); ok {
		s.outstandingChangedLocked(agent)
	}
}

// setDispatchesLocked records launch's outstanding dispatches, publishing
// for the agent it is bound to as SetOutstandingSubagents does.
func (s *AttentionStore) setDispatchesLocked(launch string, n int) {
	if !s.bridge.setDispatches(launch, n) {
		return
	}
	if agent, ok := s.bridge.launchAgent(launch); ok {
		s.outstandingChangedLocked(agent)
	}
}

// outstandingChangedLocked publishes a tracked agent's changed outstanding
// count, or finishes it if that released its hold.
func (s *AttentionStore) outstandingChangedLocked(agent string) {
	if _, tracked := s.states[agent]; !tracked {
		return
	}
	if s.bridge.of(agent).total() == 0 && s.held[agent] {
		s.setLocked(agent, AttentionFinished)
		return
	}
	s.nextRevisionLocked(agent)
	s.publishLocked(agent, s.attentionLocked(agent))
}

// BindBridgeKey files agent's live launch, connecting under bridge key key
// with launch id launch (see bridge.LaunchID), replacing any launch agent
// or key had. The supervisor binds each bridged launch before its key can
// be reported under and unbinds it (UnbindBridgeLaunch) when it ends, so
// what the bridge reports by key, and dispatches by their caller's launch
// id, reach the agent under whatever name it has then (Move carries the
// binding). Empty arguments are ignored.
func (s *AttentionStore) BindBridgeKey(key, launch, agent string) {
	if s == nil || key == "" || launch == "" || agent == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prevHolder, hadHolder := s.bridge.agent(key)
	prevBefore, before := s.bridge.of(prevHolder), s.bridge.of(agent)
	s.bridge.bind(key, launch, agent)
	if hadHolder && prevHolder != agent && s.bridge.of(prevHolder) != prevBefore {
		s.outstandingChangedLocked(prevHolder)
	}
	if s.bridge.of(agent) != before {
		s.outstandingChangedLocked(agent)
	}
}

// BoundLaunch returns the bridge key and launch id agent's live bridged
// launch is bound under; ok=false for an agent with none.
func (s *AttentionStore) BoundLaunch(agent string) (key, launch string, ok bool) {
	if s == nil {
		return "", "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bridge.boundLaunchOf(agent)
}

// IsBoundLaunch reports whether launch is the launch bound to bridge key
// key now.
func (s *AttentionStore) IsBoundLaunch(key, launch string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.bridge.boundAgent(key, launch)
	return ok
}

// UnbindBridgeLaunch retires a launch that ended, if it is still the one
// bound to key: its subagents died with it.
func (s *AttentionStore) UnbindBridgeLaunch(key, launch string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	agent, bound := s.bridge.agent(key)
	before := s.bridge.of(agent)
	if _, ok := s.bridge.unbindLaunch(key, launch); ok && bound && before.total() > 0 {
		s.outstandingChangedLocked(agent)
	}
}

// SetDispatchCounter wires the dispatch store read whenever a turn
// finishes, so a dispatch started just before is counted at once rather
// than at the next ReconcileDispatches. The counter must not call back into
// the store; it is read without the store's lock held.
func (s *AttentionStore) SetDispatchCounter(c DispatchSnapshotter) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.dispatches = c
	s.mu.Unlock()
}

// ReconcileDispatches sets every caller launch's outstanding dispatches
// from counts (each caller's count of non-terminal dispatches, keyed by
// the caller's launch id), zeroing launches it no longer names. Each
// count reaches the agent its launch is bound to when the snapshot is
// applied; an unbound launch's (a stopped agent's) holds nobody.
// gen is the snapshot's generation (see DispatchSnapshotter): a snapshot
// older than one already applied is ignored, so a tick preempted after
// reading cannot undo what a turn completion read since.
func (s *AttentionStore) ReconcileDispatches(gen uint64, counts map[string]int) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reconcileLocked(gen, counts, "")
}

// reconcileLocked applies a whole snapshot unless it is older than one
// already applied; nil counts change nothing. quiet's count is recorded
// without publishing or releasing a hold: its own transition follows. A
// rejected snapshot leaves the newest applied one in place, which counts
// every agent, so a completion never falls back on a stale count.
func (s *AttentionStore) reconcileLocked(gen uint64, counts map[string]int, quiet string) {
	if counts == nil || !s.acceptDispatchGenLocked(gen) {
		return
	}
	set := func(launch string, n int) {
		if agent, ok := s.bridge.launchAgent(launch); ok && agent == quiet {
			s.bridge.setDispatches(launch, n)
			return
		}
		s.setDispatchesLocked(launch, n)
	}
	for _, launch := range s.bridge.dispatchLaunches() {
		if _, named := counts[launch]; !named {
			set(launch, 0)
		}
	}
	for launch, n := range counts {
		set(launch, n)
	}
}

// dispatchCounts reads the counter for a finished transition; nil
// otherwise or without a counter. Called without mu held: the counter may
// take locks (the supervisor's) whose holders call into this store.
func (s *AttentionStore) dispatchCounts(state AttentionState) (uint64, map[string]int) {
	if state != AttentionFinished {
		return 0, nil
	}
	s.mu.Lock()
	c := s.dispatches
	s.mu.Unlock()
	if c == nil {
		return 0, nil
	}
	gen, counts := c.DispatchSnapshot()
	if counts == nil {
		counts = map[string]int{}
	}
	return gen, counts
}

// acceptDispatchGenLocked reports whether a snapshot of generation gen is
// no older than any applied, recording it as the newest if so.
func (s *AttentionStore) acceptDispatchGenLocked(gen uint64) bool {
	if gen < s.dispatchGen {
		return false
	}
	s.dispatchGen = gen
	return true
}

// Remove drops agent's attention (the field becomes absent) and its tokens
// while keeping its revision counter, so a later Set under the same name
// still moves forward.
func (s *AttentionStore) Remove(agent string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	delete(s.states, agent)
	delete(s.held, agent)
	delete(s.reasons, agent)
	delete(s.previews, agent)
	delete(s.ats, agent)
	delete(s.pending, agent)
	delete(s.lastToken, agent)
	retired := s.unregisterAgentLocked(agent)
	s.markDirtyLocked()
	fn := s.tokenRetired
	s.mu.Unlock()
	s.notifyRetired(fn, retired)
}

// RegisterToken routes hooks carrying token to agent. An empty token is
// ignored.
func (s *AttentionStore) RegisterToken(token, agent string) {
	if s == nil || token == "" {
		return
	}
	s.mu.Lock()
	s.tokens[token] = agent
	if s.lastToken[agent] != token {
		s.lastToken[agent] = token
		s.markDirtyLocked()
	}
	s.mu.Unlock()
}

// SetTokenRetiredHook has fn called, after the store's lock is released, with
// each token that stops routing: a launch that ended or was replaced, or an
// agent that was stopped or removed. A rename retires nothing. It is how
// state keyed to one launch (Leo Chat's approved denied actions) learns the
// launch is over.
func (s *AttentionStore) SetTokenRetiredHook(fn func(token string)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.tokenRetired = fn
	s.mu.Unlock()
}

// notifyRetired tells the hook of tokens, which must already be out of the
// token map. The caller holds no lock.
func (s *AttentionStore) notifyRetired(fn func(string), tokens []string) {
	if fn == nil {
		return
	}
	for _, t := range tokens {
		fn(t)
	}
}

// UnregisterToken stops routing token, leaving the agent's other tokens.
func (s *AttentionStore) UnregisterToken(token string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	_, was := s.tokens[token]
	delete(s.tokens, token)
	fn := s.tokenRetired
	s.mu.Unlock()
	if was {
		s.notifyRetired(fn, []string{token})
	}
}

// UnregisterAgent stops routing every token of agent and unbinds its
// bridge launch: no launch of it is live.
func (s *AttentionStore) UnregisterAgent(agent string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	retired := s.unregisterAgentLocked(agent)
	s.bridge.unbind(agent)
	fn := s.tokenRetired
	s.mu.Unlock()
	s.notifyRetired(fn, retired)
}

// unregisterAgentLocked drops every token of agent and returns them.
func (s *AttentionStore) unregisterAgentLocked(agent string) (retired []string) {
	for token, name := range s.tokens {
		if name == agent {
			delete(s.tokens, token)
			retired = append(retired, token)
		}
	}
	return retired
}

// AgentForToken returns the agent token currently routes to.
func (s *AttentionStore) AgentForToken(token string) (string, bool) {
	if s == nil || token == "" {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	name, ok := s.tokens[token]
	return name, ok
}

// GetByToken is Get for the agent token routes to; ok=false for an unknown
// or retired token or an agent with no attention yet.
func (s *AttentionStore) GetByToken(token string) (AgentAttention, bool) {
	if s == nil || token == "" {
		return AgentAttention{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	agent, ok := s.tokens[token]
	if !ok {
		return AgentAttention{}, false
	}
	if _, tracked := s.states[agent]; !tracked {
		return AgentAttention{}, false
	}
	return s.attentionLocked(agent), true
}

// SetByToken is Set for the agent token routes to, resolved and applied
// atomically so an unregister (stop, exit, delete) always wins over a late
// hook. When from is non-empty the transition applies only while the
// agent's current state is one of from; a skipped transition records
// only the dispatch snapshot it read. ok=false means no transition was
// recorded.
func (s *AttentionStore) SetByToken(token string, state AttentionState, from ...AttentionState) (AgentAttention, bool) {
	return s.setByToken(token, state, "", from, false)
}

// SetByTokenFinished is SetByToken to finished, carrying the turn's final
// assistant message as the transition's preview (empty for none).
func (s *AttentionStore) SetByTokenFinished(token, preview string) (AgentAttention, bool) {
	return s.setByToken(token, AttentionFinished, preview, nil, false)
}

// SetByTokenErrored is SetByToken to errored for a turn that failed (a
// StopFailure hook), carrying the error summary as the transition's preview.
// The summary is clamped; an empty one becomes a generic "Turn failed" so the
// failure stays distinguishable from a lifecycle errored (see TurnFailed).
func (s *AttentionStore) SetByTokenErrored(token, summary string) (AgentAttention, bool) {
	if ClampPreview(summary) == "" {
		summary = turnFailedFallback
	}
	return s.setByToken(token, AttentionErrored, summary, nil, false)
}

// SetByTokenNeedsInput moves the agent token routes to into needs_input with
// reason (clamped), resolved and applied atomically like SetByToken. A
// repeat of the same reason is not a new transition.
func (s *AttentionStore) SetByTokenNeedsInput(token string, reason AttentionReason) (AgentAttention, bool) {
	if s == nil || token == "" {
		return AgentAttention{}, false
	}
	reason = ClampAttentionReason(reason)
	s.mu.Lock()
	defer s.mu.Unlock()
	agent, ok := s.tokens[token]
	if !ok {
		return AgentAttention{}, false
	}
	if prev, has := s.reasons[agent]; s.states[agent] == AttentionNeedsInput && has && prev == reason {
		return AgentAttention{}, false
	}
	s.reasons[agent] = reason
	return s.setLocked(agent, AttentionNeedsInput), true
}

// SetByTokenInterrupted is SetByTokenFinished for an interrupt: it also
// drops the background tasks the interrupted turn had held the agent on,
// since an interrupt ends that hold whichever way it arrives.
func (s *AttentionStore) SetByTokenInterrupted(token string) (AgentAttention, bool) {
	return s.setByToken(token, AttentionFinished, "", nil, true)
}

func (s *AttentionStore) setByToken(token string, state AttentionState, preview string, from []AttentionState, dropTasks bool) (AgentAttention, bool) {
	if s == nil || token == "" {
		return AgentAttention{}, false
	}
	gen, counts := s.dispatchCounts(state)
	s.mu.Lock()
	defer s.mu.Unlock()
	agent, ok := s.tokens[token]
	if !ok {
		return AgentAttention{}, false
	}
	if len(from) > 0 && !slices.Contains(from, s.states[agent]) {
		// No transition follows: apply the snapshot as a tick would.
		s.reconcileLocked(gen, counts, "")
		return AgentAttention{}, false
	}
	s.reconcileLocked(gen, counts, agent)
	if dropTasks {
		s.bridge.clearTasks(agent)
	}
	return s.setPreviewLocked(agent, state, preview), true
}

// Move re-keys an agent's attention, tokens and bridge key binding after a
// rename and announces the attention under the new name so a stream
// consumer learns the carried state. The revision bumps past both names'
// counters: a consumer may already have seen newName at its own (possibly
// higher) revision. Tokens and the binding move even when oldName has no
// attention yet.
func (s *AttentionStore) Move(oldName, newName string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for token, name := range s.tokens {
		if name == oldName {
			s.tokens[token] = newName
		}
	}
	s.bridge.move(oldName, newName)
	if token, ok := s.lastToken[oldName]; ok {
		delete(s.lastToken, oldName)
		s.lastToken[newName] = token
	}
	delete(s.pending, oldName)
	state, ok := s.states[oldName]
	if !ok {
		return
	}
	moveKey(s.held, oldName, newName)
	moveKey(s.reasons, oldName, newName)
	moveKey(s.previews, oldName, newName)
	moveKey(s.ats, oldName, newName)
	rev := max(s.revisions[oldName], s.revisions[newName], s.floor) + 1
	delete(s.states, oldName)
	s.states[newName] = state
	s.revisions[newName] = rev
	s.reserveRevisionLocked(rev)
	s.markDirtyLocked()
	s.publishLocked(newName, s.attentionLocked(newName))
}

// Get returns agent's current attention, if it has an attention source.
func (s *AttentionStore) Get(agent string) (AgentAttention, bool) {
	if s == nil {
		return AgentAttention{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.states[agent]; !ok {
		return AgentAttention{}, false
	}
	return s.attentionLocked(agent), true
}

// All returns a copy of every agent's current attention.
func (s *AttentionStore) All() map[string]AgentAttention {
	if s == nil {
		return map[string]AgentAttention{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]AgentAttention, len(s.states))
	for agent := range s.states {
		out[agent] = s.attentionLocked(agent)
	}
	return out
}

// publishLocked runs under s.mu so events leave in revision order. Safe:
// publishers never block (the bus drops slow subscribers) and the tracker
// never takes s.mu while holding its own lock.
func (s *AttentionStore) publishLocked(agent string, att AgentAttention) {
	if s.publisher == nil {
		return
	}
	reading := AgentActivity{Activity: ActivityUnknown}
	if s.activity != nil {
		if a, ok := s.activity.Activities()[agent]; ok {
			reading = a
		}
	}
	s.publisher.Publish(Event{
		Type: EventAgentActivity,
		Payload: &AgentActivityPayload{
			Agent:         agent,
			Activity:      reading.Activity,
			CurrentAction: reading.CurrentAction,
			Attention:     &att,
		},
	})
}

// moveKey re-keys m[from] to to, dropping any value to already had.
func moveKey[V any](m map[string]V, from, to string) {
	v, ok := m[from]
	delete(m, to)
	if ok {
		delete(m, from)
		m[to] = v
	}
}
