package web

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/blackpaw-studio/leo/internal/agent"
	"github.com/blackpaw-studio/leo/internal/bridge"
	"github.com/blackpaw-studio/leo/internal/brief"
	"github.com/blackpaw-studio/leo/internal/chat"
	"github.com/blackpaw-studio/leo/internal/clienttools"
	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/consult"
	"github.com/blackpaw-studio/leo/internal/cron"
	"github.com/blackpaw-studio/leo/internal/devices"
	"github.com/blackpaw-studio/leo/internal/harness"
	"github.com/blackpaw-studio/leo/internal/leomcp"
	"github.com/blackpaw-studio/leo/internal/observe"
	"github.com/blackpaw-studio/leo/internal/peerinbox"
	"github.com/blackpaw-studio/leo/internal/presence"
	"github.com/blackpaw-studio/leo/internal/startup"
	"github.com/blackpaw-studio/leo/internal/tmux"
)

// ProcessStateInfo mirrors daemon.ProcessStateInfo to avoid import cycle.
type ProcessStateInfo struct {
	Name      string    `json:"name"`
	Status    string    `json:"status"`
	StartedAt time.Time `json:"started_at"`
	Restarts  int       `json:"restarts"`
	Ephemeral bool      `json:"ephemeral,omitempty"`
}

// ProcessStateProvider returns the state of all supervised processes.
type ProcessStateProvider interface {
	States() map[string]ProcessStateInfo
}

// SchedulerProvider exposes cron entry listing.
type SchedulerProvider interface {
	List() []cron.EntryInfo
}

// ConfigReloader reloads config and re-syncs the scheduler.
type ConfigReloader interface {
	ReloadConfig() error
}

// AgentService owns the ephemeral-agent lifecycle. It is implemented by
// *agent.Manager; web handlers delegate to it instead of driving the supervisor
// directly, so the same code path backs the web UI, channel plugins, the
// daemon socket, and the CLI. A nil AgentService disables agent UI features.
type AgentService interface {
	Spawn(ctx context.Context, spec agent.SpawnSpec) (agent.Record, error)
	List() []agent.Record
	Resolve(query string) (agent.Record, error)
	Rename(query, newName string) (agent.Record, error)
	Stop(name string, opts agent.StopOptions) error
	// SetEnvironments re-points an agent at a different ordered list of
	// named environments and restarts it with its conversation resumed.
	SetEnvironments(name string, names []string) (agent.SetEnvironmentsResult, error)
	// Wakeable reports whether name has a persisted, dormant record with
	// WakeOnMessage=true — the only dormant agents an inbound message is
	// allowed to auto-start.
	Wakeable(name string) bool
	// Start clears a dormant agent's flags and respawns it, rejoining its
	// prior session.
	Start(name string) error
	// RestartAll bounces every live agent in place, plus every recoverable
	// failed-restore record (skipping genuinely dormant, operator-stopped
	// ones), re-applying current config for template-spawned agents. Backs
	// POST /web/agents/restart.
	RestartAll() agent.RestartResult
	// Delete removes the agentstore record for name — plus its worktree and
	// branch when it has one. Refuses a live agent.
	Delete(ctx context.Context, name string, opts agent.DeleteOptions) error
	// DeletePlan resolves name and reports what Delete would remove, without
	// removing anything — the shared seam the delete confirm dialog renders
	// its text from.
	DeletePlan(name string) (agent.DeletePlan, error)
	// ResolveHandle resolves an agent name to its harness name and the
	// SessionHandle a SessionDriver needs to deliver a message to it.
	// ok=false means "not an ephemeral agent" (unknown name, or no
	// agentstore record) — callers fall back to the tmux-based claude path.
	ResolveHandle(name string) (harnessName string, h harness.SessionHandle, ok bool)
}

// Server serves the Leo web UI over HTTP.
type Server struct {
	// ConfigService is the shared leo.yaml write path (config path, write
	// lock, reloader, restart flags, exec seam). Embedded so the HTML handlers
	// use it as s.loadConfig(), s.mutateConfig(...) and so on; the daemon
	// builds it once and hands the same one to its socket routes.
	*ConfigService
	processes ProcessStateProvider
	scheduler SchedulerProvider
	agentSvc  AgentService
	// moveJobs starts agent moves and copies; nil until WithMoveJobs.
	moveJobs MoveJobs
	// codex reaches codex agents behind an app-server; nil until
	// WithCodexRouter.
	codex CodexRouter
	// tmuxBin is the daemon-resolved tmux binary; see tmuxPath.
	tmuxBin    string
	templates  *template.Template
	httpServer *http.Server
	// endStreams cancels every request context (http.Server.BaseContext), so
	// event streams and long polls return as soon as Shutdown begins instead
	// of holding httpServer.Shutdown for its grace. Nil on a Server not built
	// by New (tests).
	endStreams context.CancelFunc
	listener   net.Listener
	port       int    // port the listener is expected to bind on; used for Host/Origin checks
	apiToken   string // operator bearer token: /api/*, browser routes, and /login
	agentToken string // token exported to agents; /api/* and agent-messaging routes only
	// delegationCtx answers the agents' SessionStart/UserPromptSubmit
	// context hooks; nil until the bridge runtime is wired.
	delegationCtx  *delegationContext
	clients        atomic.Pointer[[]ClientPolicy] // external API clients, scoped per route; swapped whole by SetClients, never mutated
	allowedHosts   []string                       // extra hosts permitted beyond loopback (e.g. LAN IPs)
	trustedProxies []netip.Prefix                 // peers whose Remote-User header is trusted
	sessions       *sessionStore                  // in-memory browser sessions for cookie-based auth

	// Testability seam for exec.CommandContext (exec.Command lives on
	// ConfigService).
	execCommandContext func(context.Context, string, ...string) *exec.Cmd

	// secretResolver resolves client.hosts.<h>.api_token references for
	// GET /api/remote-host/{host}; nil uses this machine's secret stores.
	// hostname names this machine when a host sets no api_client; nil uses
	// os.Hostname. Tests replace both.
	secretResolver config.SecretResolver
	hostname       func() (string, error)

	// resolvePeerSocket and deliverPeer route live Claude messages through
	// Claude Code's documented per-session inbox. Tests replace these seams.
	resolvePeerSocket func(ctx context.Context, session string) (string, error)
	deliverPeer       func(ctx context.Context, socketPath, text string) error

	// afterInterruptBurst, if non-nil, is invoked after
	// handleWebAgentInterrupt's background delayed-Escape goroutine finishes
	// all its attempts. nil in production (no-op); tests replace it with a
	// channel send to deterministically wait for the goroutine instead of
	// sleeping past its bounded (~interruptDelayedAttempts*interruptDelayedPoll)
	// duration, so no goroutine survives past its own test and races the
	// next test's use of the package-level interrupt-burst timing vars.
	afterInterruptBurst func()
	// afterWakeDelivery, if non-nil, is invoked once a wake-on-message
	// delivery has settled. Test seam.
	afterWakeDelivery func()

	// injectPrompt delivers a message into a tmux session via the readiness-
	// probing path (tmux.InjectPrompt). Tests replace this to verify the
	// started-agent message delivery path without requiring a real tmux session.
	injectPrompt func(ctx context.Context, session, body string) error

	// resolveHandle resolves a config-defined *process* name to its harness
	// name and SessionHandle, mirroring AgentService.ResolveHandle for
	// agents. Wired at service boot (the layer that owns []ProcessSpec and
	// live procIdentity argv), the same way injectPrompt's real
	// implementation is normally supplied by the caller that owns tmux.
	// nil or a false ok return means "not found" or "claude" — the caller
	// falls back to today's tmux path either way.
	resolveHandle func(name string) (harnessName string, h harness.SessionHandle, ok bool)

	// consults runs synchronous one-off consultant subagents (leo_consult).
	consults *consult.Dispatcher
	// dispatchBridge is non-nil when dispatches can ride the claude mod
	// bridge; bridgeRouter routes agents to theirs. Both from
	// Options.Bridge, nil without one.
	dispatchBridge dispatchBridge
	bridgeRouter   *bridge.Router
	// consultIntervals paces the consult runtime loop; zero fields take the
	// production defaults. updateRoster replaces viewer.UpdateRoster when set.
	// Both are test seams.
	consultIntervals consultLoopIntervals
	updateRoster     func([]consult.Record, time.Time)
	// pollPlacement replaces the dispatcher's PollPlacement when set (a test
	// seam).
	pollPlacement func(context.Context)
	// placementTicks replaces the placement loop's ticker when set (a test
	// seam): one poll per value received.
	placementTicks <-chan time.Time
	// viewerTicks replaces the consult loop's viewer ticker, and
	// pruneConsults the dispatcher's Prune, when set (test seams).
	viewerTicks   <-chan time.Time
	pruneConsults func()
	// sweepRetention replaces the dispatcher's SweepRetention when set (a
	// test seam).
	sweepRetention func(time.Time)
	// stopConsultLoop cancels the consult runtime loop and waits for it to
	// exit. nil when no loop was started (no ParentContext).
	stopConsultLoop func()
	// startRestartReconcile starts the background restart reconcile, at most
	// once (see StartRestartReconcile).
	startRestartReconcile func()

	// activity is the read seam onto the activity tracker (internal/observe),
	// wired via WithActivityProvider. nil is a supported default: every agent
	// reports observe.ActivityUnknown in that case, so the observability API
	// works before the tracker exists / when it's not configured.
	activity observe.ActivityProvider

	// attention is the per-agent attention store, wired via WithAttention.
	// It backs both the snapshot's attention field and the agent hook
	// callback. nil leaves attention absent everywhere.
	attention *observe.AttentionStore
	// progress holds agents' advertised tasks, wired via WithProgress. It
	// backs the snapshot's tasks field, the agent progress route and task
	// dismissal. nil disables the feature.
	progress *observe.ProgressStore
	// autoCmds turns the hooks a supervised agent relays into automatic
	// command tasks and drops them when the agent reports its own (see
	// WithAutoCommands). Nil disables both.
	autoCmds *observe.AutoCommands
	// turnObserver receives every turn hook of a supervised agent (see
	// WithTurnObserver); nil drops them.
	turnObserver func(agent string, turn AgentTurn)
	// chat is Leo Chat; nil when the daemon has no chat store.
	chat *chat.Service
	// clientTools is the client-tools relay (docs/configuration/client-tools.md); nil
	// answers its routes 503.
	clientTools *clienttools.Relay

	// events is the read seam onto the (not-yet-existing) event bus, wired via
	// WithEventSource. nil is a supported default: GET /api/v1/events still
	// serves hello + heartbeats, just no bus-published events.
	events eventSource

	// runLog is the read seam onto the run log (internal/observe.RunLog),
	// wired via WithRunLog. nil is a supported default: recent_runs is then
	// built from task history alone, so in-flight runs simply don't appear
	// (matching behavior before the run log existed) rather than erroring.
	runLog runProvider

	// publisher is the write seam onto the event bus, wired via
	// WithPublisher. Only agent-to-agent message routing publishes from the
	// web layer; everything else publishes from the supervisor. nil is a
	// supported default, making publishAgentMessage a no-op.
	publisher observe.Publisher

	// messageLog is the read seam onto the agent-message log
	// (internal/observe.MessageLog), wired via WithMessageLog. nil is a
	// supported default: recent_messages is then empty, as with runLog.
	messageLog messageProvider

	// sidebarLayout is the store behind /api/v1/sidebar/layout, wired via
	// WithSidebarLayout. nil answers those routes with 503.
	sidebarLayout SidebarLayoutService
	// turns serves the agents' turn snapshots (see WithTurns).
	turns TurnsService
	// sectionRules backs POST /sidebar/layout/apply-rules; set by
	// WithSectionRules. nil answers the route with 503.
	sectionRules SectionRulesService

	// bridgeFeed and dispatches are the read seams onto the bridge feed and
	// the dispatch store's projection, wired via WithBridgeFeed and
	// WithDispatches. nil is a supported default: the snapshot then carries
	// none of the bridge or dispatch fields.
	bridgeFeed bridgeFeedProvider
	dispatches dispatchProvider

	// devices is the paired-device store; nil disables pairing and device
	// tokens. pairLimiter rate-limits POST /api/v1/pair; now is its clock
	// (a test seam, time.Now in production).
	devices     *devices.Store
	pairLimiter *pairLimiter
	now         func() time.Time
	// briefs counts each agent's turns since its brief was last written, for
	// the staleness nudge; briefSwitch caches brief.enabled.
	briefs      *brief.Tracker
	briefSwitch briefSwitch
	// briefOffers is whether each agent's MCP server offers leo_brief.
	briefOffers briefOffers
	// briefCtx serves the brief half of the context hooks; built on first use.
	briefCtxOnce sync.Once
	briefContext *briefContext

	// startAttach runs a read-only tmux client in a PTY for
	// GET /api/v1/agents/{name}/attach; attachTicker is that socket's
	// heartbeat clock. Both are test seams.
	startAttach  func(session string, cols, rows uint16) (attachProc, error)
	attachTicker func(time.Duration) (<-chan time.Time, func())
	// revocationTicker paces open device streams' token re-checks (see
	// watchDeviceRevocation). A test seam.
	revocationTicker func(time.Duration) (<-chan time.Time, func())

	// version is reported as Snapshot.LeoVersion. Wired via WithVersion;
	// empty means the caller didn't provide one.
	version string

	// machineStats backs GET /api/v1/machine; nil answers 503 (see
	// WithMachineStats).
	machineStats MachineSampler
	// presence backs /api/v1/presence; nil answers 503 (see WithPresence).
	presence *presence.Store

	// sseHeartbeat is the interval between SSE comment heartbeats on
	// GET /api/v1/events. Defaults to defaultSSEHeartbeat; tests shrink it
	// directly (same package) to avoid a 20s wait.
	sseHeartbeat time.Duration

	// sseWriteTimeout bounds each individual write on GET /api/v1/events
	// (hello, heartbeat, and event frames). Defaults to
	// defaultSSEWriteTimeout; tests shrink it directly (same package).
	sseWriteTimeout time.Duration
}

// eventSource is the narrow subscribe seam onto the event bus. Defined here
// rather than depending on the bus's concrete type, which doesn't exist in
// this package's dependency graph (internal/observe only defines the
// Publisher side) — this keeps /api/v1/events buildable and testable ahead of
// the bus landing. buffer is the subscriber's bounded channel size; a slow
// consumer that fills it is expected to be dropped by the implementation
// (the returned channel closes), not blocked on indefinitely.
type eventSource interface {
	// Subscribe registers a new subscriber and returns its channel, an
	// unsubscribe function, and the sequence number of the last event
	// published before this subscriber was registered (0 if none yet) — all
	// atomically, so the stream's opening hello frame can report a real
	// starting point with the guarantee that the first event this
	// subscriber actually receives is exactly that seq+1. See
	// observe.Bus.Subscribe's doc comment.
	Subscribe(buffer int) (<-chan observe.Event, func(), uint64)
}

// runProvider is the narrow read seam onto the run log (internal/observe's
// RunLog satisfies it structurally). Defined here rather than depending on
// RunLog's concrete type, mirroring eventSource above.
type runProvider interface {
	Recent(n int) []observe.TaskRun
}

// messageProvider is the narrow read seam onto the agent-message log
// (internal/observe's MessageLog satisfies it structurally), mirroring
// runProvider above. now is passed in rather than read inside so the age
// window stays testable without a clock seam.
type messageProvider interface {
	Recent(n int, now time.Time) []observe.AgentMessage
}

// Option configures optional Server dependencies that are not required for
// the server's existing functionality to keep working unchanged. Passing no
// options preserves pre-existing behavior for every current caller.
type Option func(*Server)

// WithClientTools wires the client-tools relay the /api/v1/client-tools and
// /api/agent/{name}/client-tools routes serve, and that provider event
// streams register with.
func WithClientTools(r *clienttools.Relay) Option {
	return func(s *Server) { s.clientTools = r }
}

// WithActivityProvider wires the activity tracker's read seam so
// GET /api/v1/state and GET /api/v1/events can report live agent activity.
// Optional; omitting it makes every agent report observe.ActivityUnknown.
func WithActivityProvider(p observe.ActivityProvider) Option {
	return func(s *Server) { s.activity = p }
}

// WithAttention wires the attention store read by GET /api/v1/state and
// written by POST /api/agent/hook. Optional.
func WithAttention(a *observe.AttentionStore) Option {
	return func(s *Server) { s.attention = a }
}

// WithTurnObserver hands every turn hook POST /api/agent/hook accepts for a
// supervised agent to fn, keyed by the agent the hook's token belongs to:
// the daemon completes persistent-task invocations from them. Optional.
func WithTurnObserver(fn func(agent string, turn AgentTurn)) Option {
	return func(s *Server) { s.turnObserver = fn }
}

// WithAutoCommands wires the tracker that publishes long shell commands as
// auto tasks from POST /api/agent/hook, and that POST /api/agent/progress
// tells when an agent reports its own task. Optional.
func WithAutoCommands(a *observe.AutoCommands) Option {
	return func(s *Server) { s.autoCmds = a }
}

// WithProgress wires the task progress store read by GET /api/v1/state and
// written by POST /api/agent/progress. Optional.
func WithProgress(p *observe.ProgressStore) Option {
	return func(s *Server) { s.progress = p }
}

// WithBridgeFeed wires the bridge feed GET /api/v1/state merges per-agent
// usage, bridge state, and attention reasons from. Optional.
func WithBridgeFeed(p bridgeFeedProvider) Option {
	return func(s *Server) { s.bridgeFeed = p }
}

// ObserveSources returns the bridge feed and dispatch counts this server
// built (or was given), for other agent projections (the daemon's local
// /state) to merge the same way GET /api/v1/state does.
func (s *Server) ObserveSources() AgentSources {
	src := AgentSources{BridgeFeed: s.bridgeFeed}
	if s.progress != nil {
		src.Tasks = s.progress
	}
	if s.dispatches != nil {
		src.Dispatches = s.dispatches
	}
	return src
}

// WithDispatches wires the dispatch projection GET /api/v1/state reads
// dispatches and outstanding dispatch counts from. Optional.
func WithDispatches(p dispatchProvider) Option {
	return func(s *Server) { s.dispatches = p }
}

// WithEventSource wires the event bus that GET /api/v1/events streams from.
// Optional; omitting it makes the stream serve only a hello event plus
// heartbeats (no bus-published events).
func WithEventSource(es eventSource) Option {
	return func(s *Server) { s.events = es }
}

// WithRunLog wires the run log GET /api/v1/state reads recent_runs from.
// Optional; omitting it makes recent_runs built from task history alone
// (no in-flight runs, and less honest completed-run timing on entries
// recorded before the run log existed).
func WithRunLog(rl runProvider) Option {
	return func(s *Server) { s.runLog = rl }
}

// WithMessageLog wires the agent-message log GET /api/v1/state reads
// recent_messages from. Optional; omitting it makes recent_messages empty.
func WithMessageLog(ml messageProvider) Option {
	return func(s *Server) { s.messageLog = ml }
}

// WithPublisher wires the event bus the web layer publishes agent-to-agent
// message activity to. Optional; omitting it silently skips those events,
// leaving every other observability signal unaffected.
func WithPublisher(p observe.Publisher) Option {
	return func(s *Server) { s.publisher = p }
}

// WithVersion sets the Leo build version reported as Snapshot.LeoVersion by
// GET /api/v1/state. Optional; omitting it reports an empty string.
func WithVersion(v string) Option {
	return func(s *Server) { s.version = v }
}

// Handler returns the server's fully wrapped HTTP handler (auth and
// middleware included), for callers that serve or test it in-process.
func (s *Server) Handler() http.Handler { return s.httpServer.Handler }

// Options bundles the knobs the web server needs that aren't part of the
// provider interfaces. Zero values disable the corresponding surface:
//   - Port must match the listener port so Host/Origin checks pass.
//   - APIToken must be non-empty for /api/* routes to work. If empty, /api/*
//     responds 500 to avoid accidentally serving the API unauthenticated.
type Options struct {
	// Config is the shared config service the daemon also serves its socket
	// config routes from, so the web banners and the socket agree on the
	// restart flags. Optional; nil builds a private one from the arguments to
	// New plus ConfigWriter and LogPath (tests, embedders).
	Config *ConfigService
	// ConfigWriter is the process-wide leo.yaml write lock, shared with the
	// daemon's IPC handlers. Optional; nil gets a private one (tests). Ignored
	// when Config is set.
	ConfigWriter *config.Writer
	Port         int
	APIToken     string
	// AgentToken is the less-privileged token handed to spawned agents as
	// LEO_API_TOKEN. Accepted on /api/* and the agent-messaging routes, and
	// rejected at /login and on the rest of the browser UI. Empty means only
	// APIToken is accepted anywhere (pre-split behaviour).
	AgentToken string
	// Clients are external, unsupervised API clients (e.g. an opencode
	// container) that hold a bearer token of their own. Each is default-deny:
	// it may POST to /web/agent/<target>/message for the targets its policy
	// names, and nothing else. Empty means no client tokens are accepted,
	// which is the behavior before this existed.
	Clients        []ClientPolicy
	AllowedHosts   []string
	TrustedProxies []string
	// LogPath is the absolute path to the service log, computed by
	// service.LogPathFor(homePath) at the layer that can import
	// internal/service (see internal/daemon/server.go's StartWeb). Optional;
	// empty disables the Service page's log tail (renders a "not
	// configured" message instead of guessing a path).
	LogPath string
	// ResolveHandle resolves a config-defined process name to its harness
	// name and SessionHandle. Optional; nil means every process is treated
	// as claude (today's behavior). Wired from service boot the same way
	// LogPath is — see internal/service/process.go.
	ResolveHandle func(name string) (harnessName string, h harness.SessionHandle, ok bool)
	// ConsultRecorder persists consult records and event streams so
	// `leo consult list` / `leo consult watch` can see work in flight.
	// Optional; nil discards recordings.
	ConsultRecorder consult.Recorder
	// ParentContext is the daemon lifetime. Accepted dispatches are canceled
	// when it ends instead of surviving a daemon shutdown.
	ParentContext context.Context
	// Startup times New's steps for the startup log. Optional; nil records
	// nothing.
	Startup *startup.Timer
	// Bridge wires the claude mod bridge into agent messaging and dispatch
	// launches. Optional; the zero value keeps everything on tmux.
	Bridge BridgeOptions
	// TmuxPath is the tmux binary the daemon resolved (tmux.Resolve's
	// Client). Empty falls back to a PATH lookup, for tests and embedders.
	TmuxPath string
	// LeoMCP is the daemon's own leo binary: the leo MCP server dispatches
	// launch, and the leo that manual task runs and `service restart` exec.
	// The zero value runs the bare "leo" from PATH.
	LeoMCP leomcp.Server
	// AttachPlacements is the daemon's registry of per-attach dispatch
	// placements; nil disables the feature.
	AttachPlacements *consult.AttachPlacements
	// Devices is the paired-device store (the iOS app). Its tokens are
	// accepted wherever APIToken is as a bearer. nil disables pairing and
	// device tokens.
	Devices *devices.Store
	// PublicURLs are web.public_urls: each one's exact host[:port] is
	// accepted in Host and Origin, so a tunnel hostname works without the
	// listener port.
	PublicURLs []string
	// Chat wires Leo Chat; the zero value leaves it off.
	Chat ChatOptions
}

// New creates a new web UI server. agentSvc may be nil if agent spawning is
// not available. extra applies optional dependencies (activity provider,
// event bus, version) via the functional-option pattern — every existing
// caller passing none keeps its current behavior unchanged.
func New(configPath string, processes ProcessStateProvider, scheduler SchedulerProvider, reloader ConfigReloader, agentSvc AgentService, opts Options, extra ...Option) *Server {
	trustedProxies, err := parseTrustedProxies(opts.TrustedProxies)
	if err != nil {
		log.Printf("web: ignoring web.trusted_proxies: %v", err)
		trustedProxies = nil
	}
	cfgSvc := opts.Config
	if cfgSvc == nil {
		cfgSvc = newPrivateConfigService(configPath, processes, reloader, agentSvc, opts)
	}
	s := &Server{
		ConfigService:      cfgSvc,
		processes:          processes,
		scheduler:          scheduler,
		agentSvc:           agentSvc,
		tmuxBin:            opts.TmuxPath,
		port:               opts.Port,
		apiToken:           opts.APIToken,
		agentToken:         opts.AgentToken,
		allowedHosts:       opts.AllowedHosts,
		trustedProxies:     trustedProxies,
		execCommandContext: exec.CommandContext,
		resolveHandle:      opts.ResolveHandle,
		sseHeartbeat:       defaultSSEHeartbeat,
		sseWriteTimeout:    defaultSSEWriteTimeout,
		devices:            opts.Devices,
		pairLimiter:        newPairLimiter(),
		now:                time.Now,
		briefs:             brief.NewTracker(),
		attachTicker:       realTicker,
		revocationTicker:   realTicker,
	}
	for _, opt := range extra {
		opt(s)
	}
	stop := opts.Startup.Step("web.New: client policies")
	s.SetClients(opts.Clients)
	stop()
	s.startAttach = func(session string, cols, rows uint16) (attachProc, error) {
		return startTmuxAttach(s.tmuxPath(), session, cols, rows)
	}
	s.resolvePeerSocket = func(ctx context.Context, session string) (string, error) {
		return peerinbox.ResolveSocket(ctx, peerinbox.DefaultExec, s.tmuxPath(), session)
	}
	s.deliverPeer = peerinbox.Deliver
	resolveCallerSession := func(caller string) (string, bool) {
		if s.processes == nil {
			return "", false
		}
		state, ok := s.processes.States()[caller]
		if !ok || (state.Status != "running" && state.Status != "starting") {
			return "", false
		}
		return agent.SessionName(caller), true
	}
	stop = opts.Startup.Step("web.New: consult runtime")
	s.setupConsultRuntime(opts, resolveCallerSession)
	stop()
	s.SetRecentConsults(s.consults.Records)

	s.injectPrompt = func(ctx context.Context, session, body string) error {
		return tmux.InjectPrompt(ctx, s.tmuxPath(), session, body)
	}
	stop = opts.Startup.Step("web.New: setupChat")
	s.setupChat(opts.Chat)
	stop()
	s.endChatLaunchesWithTheirTokens()

	s.sessions = newSessionStore(sessionTTL)
	s.parseTemplates()

	mux := http.NewServeMux()

	// Static assets
	staticFS, _ := fs.Sub(content, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))

	// Login / logout (unprotected by sessionMiddleware; they are what grants the session).
	mux.HandleFunc("GET /login", s.loginHandler)
	mux.HandleFunc("POST /login", s.loginHandler)
	mux.HandleFunc("POST /logout", s.logoutHandler)

	// Full page — / redirects to the default section; every other section
	// has its own route rendered through handlePage (handlers_pages.go).
	//
	// {$} keeps this exact: a bare "GET /" is a prefix pattern matching every
	// path, which makes unknown routes report a misleading 405 instead of 404.
	// See the unknown-route tests in web_test.go.
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/tasks", http.StatusSeeOther)
	})
	mux.HandleFunc("GET /tasks", s.handlePage("tasks", "Tasks", s.buildTasksData))
	mux.HandleFunc("GET /tasks/{name}", s.handleTaskEditPage)
	mux.HandleFunc("GET /agents", s.handlePage("agents", "Agents", s.buildAgentsData))
	mux.HandleFunc("GET /config/defaults", s.handlePage("config_defaults", "Defaults", s.buildDefaultsData))
	mux.HandleFunc("GET /config/templates", s.handlePage("config_templates", "Templates", s.buildTemplatesData))
	mux.HandleFunc("GET /config/templates/{name}", s.handleTemplateEditPage)
	mux.HandleFunc("GET /config/delegation", s.handlePage("config_delegation", "Delegation", s.buildDelegationData))
	mux.HandleFunc("GET /config/environments", s.handlePage("config_environments", "Environments", s.buildEnvironmentsData))
	mux.HandleFunc("GET /config/settings", s.handlePage("config_settings", "Settings", s.buildSettingsData))
	mux.HandleFunc("GET /service", s.handlePage("service", "Service", s.buildServiceData))

	// Partials (htmx polling targets)
	mux.HandleFunc("GET /partials/status", s.handlePartialStatus)
	mux.HandleFunc("GET /partials/task/{name}/history", s.handlePartialTaskHistory)
	mux.HandleFunc("GET /partials/task/{name}/log", s.handleTaskRunLog)

	// Utilities
	mux.HandleFunc("GET /web/cron/preview", s.handleCronPreview)
	mux.HandleFunc("GET /web/partials/harness-options", s.handleHarnessOptionsPartial)

	// Task mutations
	mux.HandleFunc("POST /web/task/{name}/toggle", s.handleTaskToggle)
	mux.HandleFunc("POST /web/task/{name}/run", s.handleTaskRun)

	// Config mutations
	mux.HandleFunc("POST /web/config/reload", s.handleConfigReload)
	mux.HandleFunc("POST /web/config/defaults", s.handleConfigDefaultsSave)
	mux.HandleFunc("POST /web/config/task/{name}", s.handleConfigTaskSave)

	// Task CRUD
	mux.HandleFunc("POST /web/task/add", s.handleTaskAdd)
	mux.HandleFunc("DELETE /web/task/{name}/delete", s.handleTaskDelete)

	// Prompt file editing
	mux.HandleFunc("GET /web/task/{name}/prompt", s.handleTaskPromptGet)
	mux.HandleFunc("POST /web/task/{name}/prompt", s.handleTaskPromptSave)

	// Template config management
	mux.HandleFunc("POST /web/config/template/{name}", s.handleConfigTemplateSave)
	mux.HandleFunc("POST /web/template/add", s.handleTemplateAdd)
	mux.HandleFunc("DELETE /web/template/{name}", s.handleTemplateDelete)
	mux.HandleFunc("POST /web/template/{name}/rename", s.handleTemplateRename)
	mux.HandleFunc("POST /web/template/{name}/override", s.handleTemplateOverride)
	mux.HandleFunc("POST /web/delegation/cell", s.handleDelegationCell)
	mux.HandleFunc("POST /web/delegation/use-for", s.handleDelegationUseFor)
	mux.HandleFunc("POST /web/delegation/active", s.handleDelegationActive)
	mux.HandleFunc("POST /web/delegation/enabled", s.handleDelegationEnabled)
	mux.HandleFunc("POST /web/delegation/hide-agents", s.handleDelegationHideAgents)
	mux.HandleFunc("GET /web/delegation/preview", s.handleDelegationPreview)
	mux.HandleFunc("POST /web/delegation/role/add", s.handleDelegationRoleAdd)
	mux.HandleFunc("POST /web/delegation/role/rename", s.handleDelegationRoleRename)
	mux.HandleFunc("POST /web/delegation/role/delete", s.handleDelegationRoleDelete)
	mux.HandleFunc("POST /web/delegation/profile/add", s.handleDelegationProfileAdd)
	mux.HandleFunc("POST /web/delegation/profile/rename", s.handleDelegationProfileRename)
	mux.HandleFunc("POST /web/delegation/profile/delete", s.handleDelegationProfileDelete)
	mux.HandleFunc("POST /web/delegation/profile/duplicate", s.handleDelegationProfileDuplicate)
	mux.HandleFunc("POST /web/delegation/profile/override", s.handleDelegationProfileOverride)

	// Settings page: Web UI + Remote client config, and remote-host CRUD —
	// full CRUD lives on one page (no separate edit page).
	mux.HandleFunc("POST /web/config/web", s.handleConfigWebSave)
	mux.HandleFunc("POST /web/config/client", s.handleConfigClientSave)
	mux.HandleFunc("POST /web/config/host/{name}", s.handleConfigHostSave)
	mux.HandleFunc("POST /web/config/environment/{name}", s.handleConfigEnvironmentSave)
	mux.HandleFunc("POST /web/environment/add", s.handleEnvironmentAdd)
	mux.HandleFunc("POST /web/environment/{name}/rename", s.handleEnvironmentRename)
	mux.HandleFunc("POST /web/environment/{name}/override", s.handleEnvironmentOverride)
	mux.HandleFunc("POST /web/follow/sync", s.handleFollowSync)
	mux.HandleFunc("DELETE /web/environment/{name}", s.handleEnvironmentDelete)
	mux.HandleFunc("POST /web/host/add", s.handleHostAdd)
	mux.HandleFunc("DELETE /web/host/{name}", s.handleHostDelete)

	// Service control
	mux.HandleFunc("POST /web/service/restart", s.handleServiceRestart)
	mux.HandleFunc("GET /web/service/logtail", s.handleServiceLogTail)

	// Agent fleet control: bounce every running agent in place, re-applying
	// current config for template-spawned agents (see agent.Manager.Restart).
	mux.HandleFunc("POST /web/agents/restart", s.handleAgentsRestart)

	// Agent management (web UI). handlePartialAgents (agents.html re-render
	// after a rename) is invoked directly by handleWebAgentRename, not
	// routed — see handlers_agents.go.
	mux.HandleFunc("POST /web/agent/spawn", s.handleWebAgentSpawn)
	mux.HandleFunc("POST /web/agent/{name}/stop", s.handleWebAgentStop)
	mux.HandleFunc("POST /web/agent/{name}/start", s.handleWebAgentStart)
	mux.HandleFunc("DELETE /web/agent/{name}", s.handleWebAgentDelete)
	mux.HandleFunc("POST /web/agent/{name}/rename", s.handleWebAgentRename)
	mux.HandleFunc("POST /web/agent/{name}/environments", s.handleWebAgentSetEnvironments)
	mux.HandleFunc("POST /web/agent/{name}/send", s.handleWebAgentSendKeys)
	mux.HandleFunc("POST /web/agent/{name}/interrupt", s.handleWebAgentInterrupt)
	mux.HandleFunc("POST /web/agent/{name}/message", s.handleWebAgentMessage)
	mux.HandleFunc("POST /web/agent/{name}/compact", s.handleWebAgentCompact)
	mux.HandleFunc("POST /web/agent/{name}/clear", s.handleWebAgentClear)

	// Agent + task management (JSON API — used by channel plugins and external
	// clients). Registered on a sub-mux so we can wrap /api/* in bearer auth
	// without affecting the browser-facing /web/* routes.
	apiMux := http.NewServeMux()
	apiMux.HandleFunc("POST /api/agent/spawn", s.handleAPIAgentSpawn)
	apiMux.HandleFunc("POST /api/agent/stop", s.handleAPIAgentStop)
	apiMux.HandleFunc("POST /api/agent/start", s.handleAPIAgentStart)
	apiMux.HandleFunc("POST /api/agent/{name}/rename", s.handleAPIAgentRename)
	apiMux.HandleFunc("POST /api/agent/{name}/environments", s.handleAPIAgentSetEnvironments)
	apiMux.HandleFunc("POST /api/agent/{name}/move", s.handleAPIAgentMove)
	apiMux.HandleFunc("POST /api/agent/hook", s.handleAPIAgentHook)
	apiMux.HandleFunc("POST /api/agent/progress", s.handleAPIAgentProgress)
	apiMux.HandleFunc("POST /api/agent/brief", s.handleAPIAgentBrief)
	apiMux.HandleFunc("POST /api/agent/brief/config", s.handleAPIAgentBriefConfig)
	apiMux.HandleFunc("POST /api/agent/brief/offered", s.handleAPIAgentBriefOffered)
	apiMux.HandleFunc("POST /api/agent/context", s.handleAPIAgentContext)
	apiMux.HandleFunc("POST /api/agent/permission", s.handleAPIPermission)
	apiMux.HandleFunc("POST /api/agent/preapprove", s.handleAPIAgentPreapprove)
	apiMux.HandleFunc("POST /api/agent/{name}/chat/post", s.handleAgentChatPost)
	apiMux.HandleFunc("POST /api/agent/{name}/chat/ask", s.handleAgentChatAsk)
	apiMux.HandleFunc("POST /api/agent/{name}/chat/ask/withdraw", s.handleAgentChatAskWithdraw)
	apiMux.HandleFunc("POST /api/agent/{name}/chat/history", s.handleAgentChatHistory)
	apiMux.HandleFunc("POST /api/agent/{name}/chat/schedule", s.handleAgentChatSchedule)
	apiMux.HandleFunc("POST /api/agent/{name}/chat/schedule/list", s.handleAgentChatScheduleList)
	apiMux.HandleFunc("POST /api/agent/{name}/chat/schedule/cancel", s.handleAgentChatScheduleCancel)
	apiMux.HandleFunc("POST /api/consult", s.handleAPIConsult)
	apiMux.HandleFunc("GET /api/delegation", s.handleAPIDelegation)
	apiMux.HandleFunc("GET /api/delegation/resolve", s.handleAPIDelegationResolve)
	apiMux.HandleFunc("GET /api/dispatch/wait", s.handleAPIDispatchWait)
	apiMux.HandleFunc("GET /api/dispatch/{id}/output", s.handleAPIDispatchOutput)
	apiMux.HandleFunc("POST /api/dispatch", s.handleAPIDispatch)
	apiMux.HandleFunc("POST /api/dispatch/{id}/send", s.handleAPIDispatchSend)
	apiMux.HandleFunc("POST /api/dispatch/{id}/report", s.handleAPIDispatchReport)
	apiMux.HandleFunc("POST /api/dispatch/{id}/permission", s.handleAPIPermission)
	apiMux.HandleFunc("GET /api/dispatch/{id}", s.handleAPIDispatchGet)
	apiMux.HandleFunc("POST /api/dispatch/{id}/cancel", s.handleAPIDispatchCancel)
	apiMux.HandleFunc("POST /api/dispatch/{id}/release", s.handleAPIDispatchRelease)
	apiMux.HandleFunc("POST /api/dispatch/viewer/close-finished", s.handleDispatchViewerCloseFinished)
	apiMux.HandleFunc("POST /api/dispatch/viewer/save-default", s.handleDispatchViewerSaveDefault)
	apiMux.HandleFunc("GET /api/agent/list", s.handleAPIAgentList)
	// Cross-host messaging (docs/specs/2026-11-09-cross-host-messaging.md):
	// hands the calling agent's MCP process a peer host's URL and token. It
	// returns a credential, so it takes the agent or operator token only.
	apiMux.HandleFunc("GET /api/remote-host/{host}", s.requireAgentOrOperatorToken(s.handleAPIRemoteHost))
	apiMux.HandleFunc("GET /api/template/list", s.handleAPITemplateList)
	apiMux.HandleFunc("GET /api/task/list", s.handleAPITaskList)
	apiMux.HandleFunc("POST /api/task/{name}/run", s.handleAPITaskRun)
	apiMux.HandleFunc("POST /api/task/{name}/toggle", s.handleAPITaskToggle)
	// Observability API (docs/specs/2026-07-31-observability-api.md): read-only
	// snapshot + SSE stream for external fleet watchers (The Den, leoterm, the
	// macOS app). Lives on apiMux so it inherits bearer auth unchanged — no new
	// auth mechanism, per the spec's Access section.
	apiMux.HandleFunc("GET /api/v1/state", s.handleAPIState)
	// Machine stats: same auth as /api/v1/state (docs/specs/2026-10-21-machine-stats.md).
	apiMux.HandleFunc("GET /api/v1/machine", s.handleAPIMachine)
	apiMux.HandleFunc("GET /api/v1/events", s.handleAPIEvents)
	// Agent control (docs/specs/2026-10-06-bridge-observe.md): operator
	// only. The agent token passes the bearer check below, so each route
	// refuses it itself; agents drive one another through /web/agent/*.
	s.registerControlRoutes(apiMux, "/api/v1/agents", s.requireOperatorToken)
	apiMux.HandleFunc("GET /api/v1/environments", s.handleAPIEnvironments)
	apiMux.HandleFunc("GET /api/v1/templates", s.handleAPITemplatesV1)
	// Follow-lead status (docs/configuration/follow-lead.md): the report GET
	// /api/v1/config/follow serves, under the observability paths. It names
	// the lead's ssh target, so it is operator only.
	apiMux.HandleFunc("GET /api/v1/follow", s.requireOperatorToken(s.handleFollowStatusAPI))
	apiMux.HandleFunc("POST /api/v1/agents/spawn", s.requireOperatorToken(s.handleAPIAgentSpawn))
	apiMux.HandleFunc("POST /api/v1/agents/{name}/environments", s.requireOperatorToken(s.handleAPIAgentSetEnvironments))
	apiMux.HandleFunc("DELETE /api/v1/agents/{name}/tasks/{id}", s.requireOperatorToken(s.handleAPIDismissTask))
	apiMux.HandleFunc("PUT /api/v1/agents/{name}/appearance", s.requireOperatorToken(AgentAppearanceHandler(s.appearanceService)))
	// Turn snapshots (docs/configuration/turn-snapshots.md): undo and redo
	// rewrite an agent's files, so they take the token alone.
	apiMux.HandleFunc("GET /api/v1/agents/{name}/turns", s.requireOperator(TurnsListHandler(s.turnsService)))
	apiMux.HandleFunc("GET /api/v1/agents/{name}/turns/{seq}/diff", s.requireOperator(TurnDiffHandler(s.turnsService)))
	apiMux.HandleFunc("POST /api/v1/agents/{name}/turns/{seq}/undo", s.requireOperatorToken(TurnUndoHandler(s.turnsService)))
	apiMux.HandleFunc("POST /api/v1/agents/{name}/turns/{seq}/redo", s.requireOperatorToken(TurnRedoHandler(s.turnsService)))
	// Sidebar sections (docs/specs/2026-12-01-sidebar-layout.md): the read
	// takes the operator as /state does, the write the token alone.
	apiMux.HandleFunc("GET /api/v1/sidebar/layout", s.requireOperator(SidebarLayoutGetHandler(s.sidebarLayoutService)))
	apiMux.HandleFunc("PUT /api/v1/sidebar/layout", s.requireOperatorToken(SidebarLayoutPutHandler(s.sidebarLayoutService)))
	apiMux.HandleFunc("POST /api/v1/sidebar/layout/apply-rules", s.requireOperatorToken(SidebarLayoutApplyRulesHandler(s.sectionRulesService)))
	// JSON config API (docs/configuration/config-api.md): the same service the
	// daemon serves on its socket, operator token only. The agent token passes
	// the bearer check above, so each route refuses it itself.
	s.RegisterConfigRoutes(apiMux, "/api/v1", s.requireOperatorToken)
	s.RegisterReloadRoute(apiMux, "/api/v1", s.requireOperatorToken)
	apiMux.HandleFunc("GET /api/v1/version", s.requireOperatorToken(s.handleAPIVersion))
	// Mac presence (docs/configuration/presence.md): holds iOS push while a
	// Mac is at the keyboard. Operator or paired-device token.
	s.registerPresenceRoutes(apiMux)
	// iOS app (docs: leo-ios spec §2). The push routes check the caller's
	// identity themselves: the device owning {id}, or the operator token.
	apiMux.HandleFunc("PUT /api/v1/devices/{id}/push", s.handleAPIDevicePush)
	apiMux.HandleFunc("DELETE /api/v1/devices/{id}/push", s.handleAPIDevicePushDelete)
	apiMux.HandleFunc("GET /api/v1/agents/{name}/attach", s.requireOperatorToken(s.handleAPIAgentAttach))
	// Leo Chat (docs/configuration/chat.md): the apps' routes, operator or
	// paired-device token only — the agent token reaches its own thread
	// through the /api/agent/{name}/chat tool routes instead.
	s.registerChatRoutes(apiMux, chatAPIPrefix, operatorAnswerOrigin, s.requireOperatorToken, s.requireOperator)
	// Cross-device agent read state for the apps' inbox: same tokens, and a
	// trusted proxy's SSO identity as on /api/v1/state.
	s.registerSeenRoutes(apiMux, s.requireOperator)
	// Client-tools relay: the apps' routes take the operator or a paired
	// device's token, the agents' list and call routes the agent token.
	s.registerClientToolsRoutes(apiMux)
	// /api/* is the agent-facing surface: both tokens work there, as do
	// paired device tokens.
	protectedAPI := bearerAuthWith([]string{s.apiToken, s.agentToken}, s.isDeviceToken, s.trustedProxies, withMoveStatusRoute(apiMux, s.handleAPIAgentMoveStatus))
	// POST /api/v1/pair is the one unauthenticated API route: the pairing
	// code in its body is the credential.
	publicAPI := http.NewServeMux()
	publicAPI.HandleFunc("POST /api/v1/pair", s.handleAPIPair)

	// Path-prefix dispatcher: /api/* is routed through bearer auth to apiMux;
	// /login, /logout, and /static/* bypass session auth (otherwise the user
	// could never log in or load the login page's stylesheet). Everything
	// else (browser UI) is wrapped in sessionMiddleware, which accepts either
	// a valid session cookie or a Bearer token. /api/* lives on its own mux so
	// bearerAuthMiddleware can wrap it independently of the browser mux's
	// session middleware.
	protectedBrowser := sessionMiddlewareWith(s.sessions, []string{s.apiToken}, s.isDeviceToken, s.trustedProxies, mux)
	// The agent-messaging routes live on the browser mux but are called by
	// the in-agent MCP server (leo_send_message, leo_interrupt, key sends),
	// so they accept the agent token too. Everything else on this mux —
	// notably the config editor, which renders env values in full — stays
	// operator-only. See agentCallableBrowserPath.
	agentCallable := sessionMiddlewareWith(s.sessions, []string{s.apiToken, s.agentToken}, s.isDeviceToken, s.trustedProxies, mux)
	root := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/pair" {
			publicAPI.ServeHTTP(w, r)
			return
		}
		// A client token is resolved first and never falls through: its
		// bearer is outside Leo's trust boundary, so it must not reach the
		// middleware that serves the operator and Leo's own agents.
		if policy, ok := s.lookupClient(extractBearer(r.Header.Get("Authorization"))); ok {
			s.serveClient(w, r, policy, mux)
			return
		}
		switch {
		case strings.HasPrefix(r.URL.Path, "/static/"):
			mux.ServeHTTP(w, r)
		case r.URL.Path == "/login", r.URL.Path == "/logout":
			mux.ServeHTTP(w, r)
		case strings.HasPrefix(r.URL.Path, "/api/"):
			protectedAPI.ServeHTTP(w, r)
		case agentCallableBrowserPath(r.URL.Path):
			agentCallable.ServeHTTP(w, r)
		default:
			protectedBrowser.ServeHTTP(w, r)
		}
	})

	// Every request — browser UI and API alike — passes through the Host +
	// Origin check. Defense in depth for the API: even with a valid token,
	// requests from a non-localhost browser context are rejected. A body-size
	// cap and baseline security headers sit above that.
	handler := hostOriginMiddleware(s.port, s.allowedHosts, s.trustedProxies, root, publicOrigins(opts.PublicURLs)...)
	handler = bodySizeMiddleware(maxRequestBodyBytes, handler, bodyLimit{path: chatUploadPath, max: maxChatUploadBody}, bodyLimit{match: isClientToolResultPath, max: maxClientToolResultBody})
	handler = securityHeadersMiddleware(handler)
	baseCtx, endStreams := context.WithCancel(context.Background())
	s.endStreams = endStreams
	s.httpServer = &http.Server{
		Handler:      handler,
		BaseContext:  func(net.Listener) context.Context { return baseCtx },
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 30 * time.Second,
	}

	return s
}

// ListenAndServe starts the web server on the given address.
func (s *Server) ListenAndServe(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("web: listening on %s: %w", addr, err)
	}
	s.listener = ln

	go func() {
		if err := s.httpServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Printf("web UI server error: %v\n", err)
		}
	}()

	return nil
}

// Shutdown gracefully stops the web server and its background consult loop.
// The loop must not outlive the server: a daemon whose parent context is
// never canceled would otherwise keep sweeping and redrawing rosters forever.
//
// Leo Chat closes first — no new calls, its held asks, permission prompts
// and deliveries cancelled and drained — so none outlives the chat store,
// which the daemon closes after this returns.
func (s *Server) Shutdown() error {
	if s.endStreams != nil {
		s.endStreams()
	}
	if s.stopConsultLoop != nil {
		s.stopConsultLoop()
	}
	if s.chat != nil {
		s.chat.Close()
	}
	if s.httpServer == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.httpServer.Shutdown(ctx)
}

// Addr returns the listener address, or empty if not listening.
func (s *Server) Addr() string {
	if s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

func (s *Server) parseTemplates() {
	funcMap := template.FuncMap{
		"statusColor": statusColor,
		"displayName": agent.DisplayName,
		"cronDesc":    describeCron,
		"relativeTime": func(t time.Time) string {
			if t.IsZero() {
				return "—"
			}
			d := time.Until(t)
			if d < 0 {
				d = time.Since(t)
				return formatDuration(d) + " ago"
			}
			return "in " + formatDuration(d)
		},
		"exitCodeClass": func(code int) string {
			if code == 0 {
				return "exit-success"
			}
			return "exit-failure"
		},
		"timeFormat": func(t time.Time) string {
			if t.IsZero() {
				return "—"
			}
			return t.Format("Jan 2 15:04")
		},
		"uptime": func(t time.Time) string {
			if t.IsZero() {
				return ""
			}
			return formatDuration(time.Since(t))
		},
		"kindName":    kindName,
		"optTypeName": optTypeName,
		// deleteConfirmText renders the delete button's hx-confirm text from
		// the same agent.DeletePlan.ConfirmText the CLI and picker use, so all
		// three surfaces describe a delete identically. branch is the row's
		// agentData.Branch — non-empty exactly when the agent has a worktree
		// (see agent.Manager.DeletePlan's isWorktree test), which is enough to
		// reconstruct the plan without a second round trip per row. The web
		// UI always offers to remove the branch too, matching the picker.
		"deleteConfirmText": func(name, branch string) string {
			plan := agent.DeletePlan{Name: name, HasWorktree: branch != "", Branch: branch}
			return fmt.Sprintf("delete %s? %s", agent.DisplayName(name), plan.ConfirmText(true))
		},
		"truncate": func(s string, maxLen int) string {
			runes := []rune(s)
			if len(runes) <= maxLen {
				return s
			}
			return string(runes[:maxLen]) + "\n... (truncated)"
		},
	}

	s.templates = template.Must(template.New("").Funcs(funcMap).ParseFS(content, "templates/*.html", "templates/**/*.html"))
}

func statusColor(status string) string {
	switch status {
	case "running":
		return "status-running"
	case "restarting":
		return "status-restarting"
	case "stopped":
		return "status-stopped"
	default:
		return "status-disabled"
	}
}

func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	if d < 24*time.Hour {
		h := int(d.Hours())
		m := int(d.Minutes()) % 60
		if m == 0 {
			return fmt.Sprintf("%dh", h)
		}
		return fmt.Sprintf("%dh %dm", h, m)
	}
	days := int(d.Hours()) / 24
	hours := int(d.Hours()) % 24
	if hours == 0 {
		return fmt.Sprintf("%dd", days)
	}
	return fmt.Sprintf("%dd %dh", days, hours)
}
