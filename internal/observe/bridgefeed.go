package observe

import (
	"crypto/sha256"
	"encoding/json"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/blackpaw-studio/leo/internal/bridge"
)

// FeedClock is the bridge feed's time source: Now for throttle windows and
// AfterFunc for the trailing activity edge. stop reports whether it
// prevented the call.
type FeedClock interface {
	Now() time.Time
	AfterFunc(d time.Duration, fn func()) (stop func() bool)
}

type realFeedClock struct{}

func (realFeedClock) Now() time.Time { return time.Now() }

func (realFeedClock) AfterFunc(d time.Duration, fn func()) func() bool {
	return time.AfterFunc(d, fn).Stop
}

// KeyResolver maps a bridge key to the supervised agent it belongs to.
// ok=false for keys that are not agents (dispatch keys, unknown launches);
// the feed ignores their events.
type KeyResolver interface {
	AgentForKey(key string) (agent string, ok bool)
}

// KeyResolverFunc adapts a function to KeyResolver.
type KeyResolverFunc func(key string) (string, bool)

// AgentForKey calls f.
func (f KeyResolverFunc) AgentForKey(key string) (string, bool) { return f(key) }

// MaxUsageCostUSD caps any one cost the bridge feed accepts or accumulates;
// a reported total above it is treated as malformed.
const MaxUsageCostUSD = 1e6

// compactDedupWindow is how close two reports of one compaction phase must
// be to count as the same one: the PreCompact/PostCompact hooks and the mod's
// own report of its compaction land together.
const compactDedupWindow = 5 * time.Second

// maxFeedSeenEvents bounds each agent's replay-dedup memory.
const maxFeedSeenEvents = 64

// BridgeFeed projects the claude mod bridge's events into the
// observability API: it is a bridge hub Subscriber that keeps each bridged
// agent's usage, subagents, attention reason and running tool (read through
// BridgeAgents), drives the attention store's turn transitions, and
// publishes the agent_turn_*, agent_session_ended, agent_compaction,
// agent_usage and (coalesced) agent_activity events. All methods are
// nil-safe and safe for concurrent use.
//
// State is kept by bridge key, which is fixed for a launch, never by the
// agent's name, which a rename changes: a key's current name is resolved
// only to publish an event and to read the state (BridgeAgents), so a
// rename or a name swap can never file one agent's state under another.
type BridgeFeed struct {
	resolve   KeyResolver
	publisher Publisher
	attention *AttentionStore
	activity  ActivityProvider
	clock     FeedClock
	connected func(key string) bool

	mu     sync.Mutex
	agents map[string]*feedAgent // by bridge key
	// git is each agent's uncommitted change size as last handed to
	// SetGitStats, by agent name (it comes from the agent's workspace, not
	// its bridge). It rides on usage once the agent has any.
	git map[string]GitStats
	// harness is the usage of agents whose harness reports it without the
	// bridge (codex, pi, ...), as last handed to SetHarnessUsage, by source
	// and then agent name. An agent with bridged usage shows that instead.
	harness map[string]map[string]AgentUsage
}

// feedAgent is one bridge key's projection.
type feedAgent struct {
	key string
	gen uint64
	// launch is the launch id (bridge.LaunchID) the state belongs to: the
	// key's newest launch the feed has heard from. Reports from any other
	// launch are dropped, and the attention store applies this one's only
	// while it is bound.
	launch string

	sessionID   string
	session     UsageTotals
	incarnation UsageTotals
	// sessionCost is the session's running cost as last reported, so a
	// turn's cost is the difference.
	sessionCost float64
	context     *ContextUsage
	hasUsage    bool
	// model, effort and rateLimits are what the harness last observed. They
	// outlive a session. model and effort die with the launch (relaunch
	// clears them: a new process has not said what it runs); rateLimits
	// deliberately survive a relaunch, being account-scoped, and are replaced
	// by the next report that carries them.
	model      string
	effort     string
	rateLimits []RateLimit

	subagents int
	// hookSubagents holds the ids of the subagents the SubagentStart/Stop
	// hooks reported running, so a repeated hook counts once. It dies with
	// the launch.
	hookSubagents map[string]bool
	reason        *AttentionReason
	action        *Action
	// compacted is when each compaction phase (see compactKey) was last
	// published, so a phase reported by both the harness hooks and the mod
	// within compactDedupWindow publishes once.
	compacted map[string]time.Time

	// seen holds digests, not the ids, so its size is fixed whatever the
	// mod sends.
	seen      map[[sha256.Size]byte]bool
	seenOrder [][sha256.Size]byte

	lastActivity time.Time
	stopTrailing func() bool
	// trailingGen identifies the armed trailing callback; a callback that
	// finds it moved on (an immediate edge published since) does nothing.
	trailingGen uint64
}

// BridgeFeedOption configures a BridgeFeed.
type BridgeFeedOption func(*BridgeFeed)

// WithFeedAttention wires the attention store the feed drives turn and
// needs_input transitions and subagent counts into.
func WithFeedAttention(s *AttentionStore) BridgeFeedOption {
	return func(f *BridgeFeed) { f.attention = s }
}

// WithFeedActivity wires the tracker whose activity reading rides along on
// the feed's agent_activity events.
func WithFeedActivity(p ActivityProvider) BridgeFeedOption {
	return func(f *BridgeFeed) { f.activity = p }
}

// WithFeedClock replaces the wall clock (tests).
func WithFeedClock(c FeedClock) BridgeFeedOption {
	return func(f *BridgeFeed) { f.clock = c }
}

// WithFeedConnected wires the check BridgeAgents reports each agent's
// bridge link from. Without it every agent reads as absent.
func WithFeedConnected(fn func(key string) bool) BridgeFeedOption {
	return func(f *BridgeFeed) { f.connected = fn }
}

// NewBridgeFeed builds a feed resolving bridge keys through resolve and
// publishing through publisher (nil publishes nothing).
func NewBridgeFeed(resolve KeyResolver, publisher Publisher, opts ...BridgeFeedOption) *BridgeFeed {
	f := &BridgeFeed{
		resolve:   resolve,
		publisher: publisher,
		clock:     realFeedClock{},
		agents:    map[string]*feedAgent{},
	}
	for _, opt := range opts {
		opt(f)
	}
	return f
}

// BridgeAgents returns each bridged agent's projected state, under the
// name its key resolves to now. A key no agent holds is omitted and its
// state dropped (the agent was deleted). Should two keys briefly resolve
// to one name (its launch's key changed between the lookups), the newer
// launch's state wins.
func (f *BridgeFeed) BridgeAgents() map[string]BridgeAgentState {
	out := map[string]BridgeAgentState{}
	if f == nil || f.resolve == nil {
		return out
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	// A key whose launch retired (its successor has not reported yet) is
	// omitted.
	bound := f.boundAgentsLocked()
	for name, st := range bound {
		out[name] = f.viewLocked(name, st)
	}
	for name := range f.harnessNamesLocked() {
		if bs, ok := out[name]; ok && bs.Usage != nil {
			continue // bridged usage wins
		}
		bs := out[name] // the zero state when the agent has no bridge
		u := f.harnessUsageLocked(name)
		bs.Usage = &u
		out[name] = bs
	}
	return out
}

// boundLocked reports whether st's launch is still the one bound to its key
// in the attention store; always true without one.
func (f *BridgeFeed) boundLocked(st *feedAgent) bool {
	return f.attention == nil || f.attention.IsBoundLaunch(st.key, st.launch)
}

func (f *BridgeFeed) viewLocked(name string, st *feedAgent) BridgeAgentState {
	bs := BridgeAgentState{Bridge: BridgeAbsent, Subagents: st.subagents, Reason: cloneOf(st.reason), CurrentAction: cloneOf(st.action)}
	if f.connected != nil && f.connected(st.key) {
		bs.Bridge = BridgeConnected
	}
	if st.hasUsage {
		u := f.usageLocked(name, st)
		bs.Usage = &u
	}
	return bs
}

// OnBridgeEvent folds one bridge event into the agent's projection.
func (f *BridgeFeed) OnBridgeEvent(ev bridge.Event) {
	if f == nil || f.resolve == nil {
		return
	}
	name, ok := f.resolve.AgentForKey(ev.Agent)
	if !ok || name == "" {
		return
	}
	if !bridge.ValidSessionID(ev.SessionID) {
		// Mod-supplied and published: never store or echo a malformed one.
		ev.SessionID = ""
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.attention != nil && !f.attention.IsBoundLaunch(ev.Agent, ev.LaunchID) {
		// A launch that retired after the hub accepted this report: it
		// must not reach (or be published as) its successor's.
		return
	}
	st, ok := f.agents[ev.Agent]
	switch {
	case !ok:
		st = &feedAgent{key: ev.Agent, launch: ev.LaunchID}
		f.agents[ev.Agent] = st
	case st.launch == ev.LaunchID:
	case ev.Gen > st.gen:
		// The key's newest launch (generations only grow): what the
		// launch it replaced left goes with it.
		st.relaunch(ev.LaunchID)
	default:
		// A late report from a launch the key has moved past.
		return
	}
	if ev.EventID != "" && st.replayed(sha256.Sum256([]byte(ev.Name+"\x00"+ev.EventID))) {
		return
	}
	freshLaunch := ev.Gen != 0 && ev.Gen != st.gen
	usageChanged := st.observeLaunch(ev)
	switch ev.Name {
	case bridge.ReportHello:
		// Every reconnect says hello. The mod's own count wins; without
		// one, only a fresh launch (whose subagents died with it) resets.
		switch {
		case ev.Subagents != nil:
			f.setSubagentsLocked(name, st, ev.Subagents.Running)
		case freshLaunch:
			f.setSubagentsLocked(name, st, 0)
		}
	case bridge.EventTurnStart:
		f.publish(EventAgentTurnStarted, &AgentTurnStartedPayload{Agent: name, SessionID: ev.SessionID})
		f.attention.BeginBridgeTurn(st.key, st.launch)
	case bridge.EventTurnComplete:
		f.turnCompleteLocked(name, st, ev)
		return
	case bridge.EventSessionEnd:
		st.action, st.reason = nil, nil
		f.publish(EventAgentSessionEnded, &AgentSessionEndedPayload{Agent: name, SessionID: ev.SessionID, Reason: ClampDetail(ev.Reason)})
		f.attention.ClearBridgeTasks(st.key, st.launch)
	case bridge.EventActivity:
		f.activityLocked(name, st, ev.Activity)
	case bridge.EventAttention:
		f.attentionLocked(name, st, ev.Attention)
	case bridge.EventSubagents:
		if ev.Subagents != nil {
			f.setSubagentsLocked(name, st, ev.Subagents.Running)
		}
	case bridge.EventCompact:
		f.compactLocked(name, st, ev.Compact)
	case bridge.EventEffort:
		if ev.Effort != "" && ev.Effort != st.effort {
			st.effort, st.hasUsage = ev.Effort, true
			usageChanged = true
		}
	}
	if st.applyUsage(ev.Usage) || usageChanged {
		f.publishUsageLocked(name, st)
	}
}

func (f *BridgeFeed) turnCompleteLocked(name string, st *feedAgent, ev bridge.Event) {
	st.action, st.reason = nil, nil
	p := &AgentTurnCompletedPayload{Agent: name, SessionID: ev.SessionID, Outcome: TurnCompleted, Preview: ClampPreview(ev.Message)}
	if ev.Reason == "aborted" {
		p.Outcome = TurnAborted
	}
	if t := ev.Tokens; t != nil {
		p.Tokens = TurnTokens{Input: t.Input, Output: t.Output, CacheRead: t.CacheRead, CacheCreation: t.CacheCreation}
		st.addTokens(addSaturating(addSaturating(t.Input, t.Output), addSaturating(t.CacheRead, t.CacheCreation)))
	}
	observedChanged := false
	if len(ev.Usage) > 0 {
		model, limits := st.model, st.rateLimits
		_, cost, ok := st.foldUsage(ev.Usage)
		if ok {
			p.CostUSD = &cost
		}
		p.Context = cloneOf(st.context)
		observedChanged = st.model != model || !equalRateLimits(st.rateLimits, limits)
	}
	f.publish(EventAgentTurnCompleted, p)
	if observedChanged {
		// Cost and context ride the turn event; what the turn event cannot
		// carry (model, rate limits) is published as usage.
		f.publishUsageLocked(name, st)
	}
	f.attention.CompleteBridgeTurn(st.key, st.launch, pendingTasks(ev))
}

// pendingTasks is how many background tasks the completed turn left
// running. Only tasks count: a wakeup (cron or timer) is idle waiting. An
// aborted turn is an interrupt, which lets go of what the turn started.
func pendingTasks(ev bridge.Event) int {
	if ev.Pending == nil || ev.Reason == "aborted" {
		return 0
	}
	n := 0
	for _, count := range ev.Pending.Tasks {
		n += max(count, 0) // the parser bounds both the types and each count
	}
	return n
}

func (f *BridgeFeed) activityLocked(name string, st *feedAgent, r *bridge.ActivityReport) {
	if r == nil {
		return
	}
	st.action = nil
	if detail := strings.TrimSpace(r.Tool + " " + r.Summary); r.Tool != "" {
		st.action = &Action{Kind: ActionKindTool, Detail: ClampDetail(detail)}
	}
	f.throttleActivityLocked(name, st)
}

// throttleActivityLocked publishes agent_activity at most once per
// ActivityMinInterval per agent: at once when the last one is older, or
// else once the interval ends, carrying the latest reading then.
func (f *BridgeFeed) throttleActivityLocked(name string, st *feedAgent) {
	now := f.clock.Now()
	if st.lastActivity.IsZero() || now.Sub(st.lastActivity) >= ActivityMinInterval {
		st.cancelTrailing()
		f.publishActivityLocked(name, st, now)
		return
	}
	if st.stopTrailing != nil {
		return
	}
	st.trailingGen++
	gen, launch := st.trailingGen, st.launch
	st.stopTrailing = f.clock.AfterFunc(st.lastActivity.Add(ActivityMinInterval).Sub(now), func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if st.trailingGen != gen || st.stopTrailing == nil || f.agents[st.key] != st {
			return
		}
		st.stopTrailing = nil
		// The launch it was armed for may have retired since.
		if st.launch != launch || !f.boundLocked(st) {
			return
		}
		// The agent may have been renamed since: publish under the name
		// its key resolves to now, or not at all if none holds it.
		if current, ok := f.resolve.AgentForKey(st.key); ok && current != "" {
			f.publishActivityLocked(current, st, f.clock.Now())
		}
	})
}

// relaunch hands the state to launch, the key's newer launch: the prompt,
// tool, subagents and pending activity edge of the one it replaced died
// with it. Usage carries over as observeLaunch decides (a resumed session
// keeps its session totals).
func (st *feedAgent) relaunch(launch string) {
	st.cancelTrailing()
	st.launch = launch
	st.subagents, st.hookSubagents, st.reason, st.action = 0, nil, nil, nil
	st.seen, st.seenOrder = nil, nil
	st.model, st.effort = "", ""
}

// cancelTrailing disarms a pending trailing edge, including one whose
// callback is already waiting for the lock.
func (st *feedAgent) cancelTrailing() {
	if st.stopTrailing == nil {
		return
	}
	st.stopTrailing()
	st.stopTrailing = nil
	st.trailingGen++
}

func (f *BridgeFeed) publishActivityLocked(name string, st *feedAgent, now time.Time) {
	st.lastActivity = now
	if f.publisher == nil {
		return
	}
	reading := AgentActivity{Activity: ActivityUnknown}
	if f.activity != nil {
		if a, ok := f.activity.Activities()[name]; ok {
			reading = a
		}
	}
	p := &AgentActivityPayload{Agent: name, Activity: reading.Activity, CurrentAction: cloneOf(st.action)}
	if att, ok := f.attention.Get(name); ok {
		p.Attention = &att
	}
	f.publisher.Publish(Event{Type: EventAgentActivity, Payload: p})
}

func (f *BridgeFeed) attentionLocked(name string, st *feedAgent, r *bridge.AttentionReport) {
	if r == nil {
		return
	}
	if r.State != bridge.AttentionNeedsInput {
		st.reason = nil
		f.attention.AdvanceBridge(st.key, st.launch, AttentionWorking, AttentionNeedsInput)
		return
	}
	reason := ClampAttentionReason(AttentionReason{Kind: AttentionReasonKind(r.Kind), Tool: r.Tool, Detail: r.Summary})
	st.reason = &reason
	f.attention.AdvanceBridgeNeedsInput(st.key, st.launch, reason)
}

func (f *BridgeFeed) setSubagentsLocked(name string, st *feedAgent, n int) {
	st.subagents = max(n, 0)
	st.hookSubagents = nil
	f.attention.SetOutstandingSubagents(st.key, st.launch, st.subagents)
}

// HookSubagent records one SubagentStart (running) or SubagentStop hook of
// agent's bridged launch: the count is the distinct subagent ids running. A
// launch's first report replaces whatever a previous launch of the key left,
// and an agent with no bridged launch is ignored.
func (f *BridgeFeed) HookSubagent(agent, id string, running bool) {
	if f == nil || id == "" {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	st, ok := f.hookStateLocked(agent)
	if !ok || st.hookSubagents[id] == running {
		return
	}
	next := make(map[string]bool, len(st.hookSubagents)+1)
	for known := range st.hookSubagents {
		next[known] = true
	}
	if running {
		next[id] = true
	} else {
		delete(next, id)
	}
	st.hookSubagents = next
	st.subagents = len(next)
	f.attention.SetOutstandingSubagents(st.key, st.launch, st.subagents)
}

// HookCompaction publishes one compaction phase reported by a harness hook
// for agent's bridged launch.
func (f *BridgeFeed) HookCompaction(agent string, phase CompactionPhase, trigger CompactionTrigger) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if st, ok := f.hookStateLocked(agent); ok {
		f.publishCompactionLocked(agent, st, phase, trigger)
	}
}

// hookStateLocked is agent's projection for its bound launch, made when the
// launch has reported nothing yet and handed over when the key moved to a
// newer launch.
func (f *BridgeFeed) hookStateLocked(agent string) (*feedAgent, bool) {
	if f.attention == nil {
		return nil, false
	}
	key, launch, ok := f.attention.BoundLaunch(agent)
	if !ok {
		return nil, false
	}
	st, known := f.agents[key]
	switch {
	case !known:
		st = &feedAgent{key: key, launch: launch}
		f.agents[key] = st
	case st.launch != launch:
		st.relaunch(launch)
	}
	return st, true
}

func (f *BridgeFeed) compactLocked(name string, st *feedAgent, r *bridge.CompactReport) {
	if r == nil {
		return
	}
	f.publishCompactionLocked(name, st, CompactionPhase(r.Phase), CompactionTrigger(r.Trigger))
}

func (f *BridgeFeed) publishCompactionLocked(name string, st *feedAgent, phase CompactionPhase, trigger CompactionTrigger) {
	now, key := f.clock.Now(), string(phase)+"|"+string(trigger)
	if at, ok := st.compacted[key]; ok && now.Sub(at) < compactDedupWindow {
		return
	}
	if st.compacted == nil {
		st.compacted = map[string]time.Time{}
	}
	st.compacted[key] = now
	p := &AgentCompactionPayload{Agent: name, Phase: phase, Trigger: trigger}
	if st.context != nil {
		pct := st.context.Percent
		p.ContextPercent = &pct
	}
	f.publish(EventAgentCompaction, p)
}

func (f *BridgeFeed) publish(typ EventType, p Payload) {
	if f.publisher != nil {
		f.publisher.Publish(Event{Type: typ, Payload: p})
	}
}

// replayed reports whether id was seen already, remembering it.
func (st *feedAgent) replayed(id [sha256.Size]byte) bool {
	if st.seen[id] {
		return true
	}
	if st.seen == nil {
		st.seen = map[[sha256.Size]byte]bool{}
	}
	st.seen[id] = true
	st.seenOrder = append(st.seenOrder, id)
	if len(st.seenOrder) > maxFeedSeenEvents {
		delete(st.seen, st.seenOrder[0])
		st.seenOrder = st.seenOrder[1:]
	}
	return false
}

// observeLaunch starts over on a new generation (a respawn, or a new
// agent that took a deleted one's key): the incarnation totals, and the
// prompt and tool the previous launch was blocked on or running, are
// superseded. The session totals reset on a new session id. It reports
// whether usage already reported changed.
func (st *feedAgent) observeLaunch(ev bridge.Event) bool {
	changed := false
	if ev.Gen != 0 && ev.Gen != st.gen {
		if st.gen != 0 {
			st.incarnation = UsageTotals{}
			st.reason, st.action = nil, nil
			changed = st.hasUsage
		}
		st.gen = ev.Gen
	}
	if ev.SessionID != "" && ev.SessionID != st.sessionID {
		if st.sessionID != "" {
			st.session, st.sessionCost, st.context = UsageTotals{}, 0, nil
			changed = changed || st.hasUsage
		}
		st.sessionID = ev.SessionID
	}
	return changed
}

func (st *feedAgent) addTokens(n int64) {
	st.hasUsage = true
	st.session.Tokens = addSaturating(st.session.Tokens, n)
	st.incarnation.Tokens = addSaturating(st.incarnation.Tokens, n)
}

// modUsage is the part of the mod's session usage ($.session.usage()) the
// feed reads: the session's running cost and the context window fill.
type modUsage struct {
	Cost *struct {
		USD *float64 `json:"usd"`
	} `json:"cost"`
	Context *struct {
		Tokens  *int64   `json:"tokens"`
		Window  *int64   `json:"window"`
		Percent *float64 `json:"percent"`
		// Breakdown is decoded apart so a malformed one costs only itself.
		Breakdown json.RawMessage `json:"breakdown"`
	} `json:"context"`
	// Model is the id the mod adds next to the host's usage.
	Model *string `json:"model"`
	// RateLimits entries are decoded one by one; nil means not reported.
	RateLimits *[]json.RawMessage `json:"rateLimits"`
}

// applyUsage folds a session usage report in, reporting whether it changed
// anything.
func (st *feedAgent) applyUsage(raw json.RawMessage) bool {
	changed, _, _ := st.foldUsage(raw)
	return changed
}

// foldUsage folds a session usage report in. cost is what the session
// spent since the previous report, valid when hasCost. Malformed or
// out-of-range values are ignored.
func (st *feedAgent) foldUsage(raw json.RawMessage) (changed bool, cost float64, hasCost bool) {
	if len(raw) == 0 {
		return false, 0, false
	}
	var u modUsage
	if json.Unmarshal(raw, &u) != nil {
		return false, 0, false
	}
	if u.Cost != nil && u.Cost.USD != nil && validAmount(*u.Cost.USD) {
		total := *u.Cost.USD
		cost, hasCost = total-st.sessionCost, true
		if cost < 0 {
			// The running total went backwards: a new session the
			// feed did not see begin. Count it from zero.
			cost = total
		}
		if total != st.sessionCost {
			st.sessionCost = total
			st.session.CostUSD = total
			st.incarnation.CostUSD = min(st.incarnation.CostUSD+cost, MaxUsageCostUSD)
			changed = true
		}
	}
	if c := u.Context; c != nil && c.Tokens != nil && c.Window != nil && c.Percent != nil &&
		*c.Tokens >= 0 && *c.Window >= 0 && validAmount(*c.Percent) {
		next := ContextUsage{Tokens: *c.Tokens, Window: *c.Window, Percent: *c.Percent}
		if st.context != nil {
			// A report without a usable breakdown keeps the last one.
			next.Breakdown, next.CompactAt = st.context.Breakdown, st.context.CompactAt
		}
		var bd hostBreakdown
		if len(c.Breakdown) > 0 && json.Unmarshal(c.Breakdown, &bd) == nil {
			next.Breakdown, next.CompactAt = foldBreakdown(bd), compactAt(bd, *c.Window)
		}
		if st.context == nil || *st.context != next {
			st.context = &next
			changed = true
		}
	}
	if u.Model != nil {
		if m := cleanModel(*u.Model); m != st.model {
			st.model = m
			changed = true
		}
	}
	if u.RateLimits != nil {
		if limits := foldRateLimits(*u.RateLimits); !equalRateLimits(limits, st.rateLimits) {
			st.rateLimits = limits
			changed = true
		}
	}
	if changed {
		st.hasUsage = true
	}
	return changed, cost, hasCost
}

// usageLocked is st's usage as agent name's row shows it: what the bridge
// reported plus the agent's workspace git stats.
func (f *BridgeFeed) usageLocked(name string, st *feedAgent) AgentUsage {
	u := st.usage()
	if g, ok := f.git[name]; ok {
		u.Git = &g
	}
	return u
}

func (f *BridgeFeed) publishUsageLocked(name string, st *feedAgent) {
	f.publish(EventAgentUsage, &AgentUsagePayload{Agent: name, Usage: f.usageLocked(name, st)})
}

// SetGitStats replaces every agent's git stats (by agent name; an agent
// absent from stats has none) and publishes agent_usage for each agent whose
// stats changed and that already has usage. Stats for an agent without usage
// are held, and ride on its first.
func (f *BridgeFeed) SetGitStats(stats map[string]GitStats) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	next := maps.Clone(stats)
	prev := f.git
	f.git = next
	changed := map[string]bool{}
	for name, g := range next {
		if old, ok := prev[name]; !ok || old != g {
			changed[name] = true
		}
	}
	for name := range prev {
		if _, ok := next[name]; !ok {
			changed[name] = true
		}
	}
	if len(changed) == 0 {
		return
	}
	bound := f.boundAgentsLocked()
	for name := range changed {
		switch st, isBridged := bound[name]; {
		case isBridged && st.hasUsage:
			f.publishUsageLocked(name, st)
		case f.hasHarnessUsageLocked(name):
			f.publishHarnessUsageLocked(name)
		}
	}
}

// harnessAgentLocked is name's harness-reported usage across sources. An
// agent runs one harness, so at most one source names it; when two ever do,
// the alphabetically first source wins so the choice is stable.
func (f *BridgeFeed) harnessAgentLocked(name string) (AgentUsage, bool) {
	for _, source := range slices.Sorted(maps.Keys(f.harness)) {
		if u, ok := f.harness[source][name]; ok {
			return u, true
		}
	}
	return AgentUsage{}, false
}

func (f *BridgeFeed) hasHarnessUsageLocked(name string) bool {
	_, ok := f.harnessAgentLocked(name)
	return ok
}

// harnessNamesLocked is every agent any source reports usage for.
func (f *BridgeFeed) harnessNamesLocked() map[string]struct{} {
	names := map[string]struct{}{}
	for _, agents := range f.harness {
		for name := range agents {
			names[name] = struct{}{}
		}
	}
	return names
}

// harnessUsageLocked is name's harness-reported usage plus its workspace git
// stats, as its row shows it.
func (f *BridgeFeed) harnessUsageLocked(name string) AgentUsage {
	u, _ := f.harnessAgentLocked(name)
	u = cloneUsage(u)
	if g, ok := f.git[name]; ok {
		u.Git = &g
	}
	return u
}

func (f *BridgeFeed) publishHarnessUsageLocked(name string) {
	f.publish(EventAgentUsage, &AgentUsagePayload{Agent: name, Usage: f.harnessUsageLocked(name)})
}

// SetHarnessUsage replaces the usage one source (a poller: "codex", "pi", ...)
// reports for its agents without the bridge (by agent name; an agent absent
// from usage has none) and publishes agent_usage for each agent whose usage
// changed. Other sources' agents are untouched. An agent that also has bridged
// usage keeps showing that, so nothing is published for it. An agent that
// dropped out is removed without an event, as with SetGitStats.
func (f *BridgeFeed) SetHarnessUsage(source string, usage map[string]AgentUsage) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	next := make(map[string]AgentUsage, len(usage))
	for name, u := range usage {
		next[name] = cloneUsage(u)
	}
	prev := f.harness[source]
	if f.harness == nil {
		f.harness = map[string]map[string]AgentUsage{}
	}
	if len(next) == 0 {
		delete(f.harness, source)
	} else {
		f.harness[source] = next
	}
	var changed []string
	for name, u := range next {
		if old, ok := prev[name]; !ok || !reflect.DeepEqual(old, u) {
			changed = append(changed, name)
		}
	}
	if len(changed) == 0 {
		return
	}
	bound := f.boundAgentsLocked()
	for _, name := range changed {
		if st, ok := bound[name]; ok && st.hasUsage {
			continue
		}
		f.publishHarnessUsageLocked(name)
	}
}

// cloneUsage copies u so a retained map cannot be changed through the
// caller's pointers and slices.
func cloneUsage(u AgentUsage) AgentUsage {
	u.Context = cloneOf(u.Context)
	u.Git = cloneOf(u.Git)
	u.RateLimits = slices.Clone(u.RateLimits)
	return u
}

// GitStats returns a copy of the git stats last handed to SetGitStats.
func (f *BridgeFeed) GitStats() map[string]GitStats {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.git)
}

// boundAgentsLocked is each live agent's current projection by name, as
// BridgeAgents resolves it (the newer launch wins a name two keys briefly
// share; unresolvable keys are dropped).
func (f *BridgeFeed) boundAgentsLocked() map[string]*feedAgent {
	owned := map[string]*feedAgent{}
	if f.resolve == nil {
		return owned
	}
	for key, st := range f.agents {
		name, ok := f.resolve.AgentForKey(key)
		if !ok || name == "" {
			st.cancelTrailing()
			delete(f.agents, key)
			continue
		}
		if !f.boundLocked(st) {
			continue
		}
		if cur, taken := owned[name]; !taken || st.gen > cur.gen {
			owned[name] = st
		}
	}
	return owned
}

func (st *feedAgent) usage() AgentUsage {
	return AgentUsage{
		SessionID: st.sessionID, Session: st.session, Incarnation: st.incarnation, Context: cloneOf(st.context),
		Model: st.model, Effort: st.effort, RateLimits: slices.Clone(st.rateLimits),
	}
}

// validAmount reports whether v is a finite amount in [0, MaxUsageCostUSD].
func validAmount(v float64) bool { return v >= 0 && v <= MaxUsageCostUSD }

func addSaturating(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func cloneOf[T any](p *T) *T {
	if p == nil {
		return nil
	}
	c := *p
	return &c
}
