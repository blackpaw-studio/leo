package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/blackpaw-studio/leo/internal/agentstore"
	"github.com/blackpaw-studio/leo/internal/bridge"
	"github.com/blackpaw-studio/leo/internal/observe"
	"github.com/blackpaw-studio/leo/internal/peercred"
	"github.com/blackpaw-studio/leo/internal/procown"
	"github.com/blackpaw-studio/leo/internal/tmux"
)

// toldFileName is the told-delegation store, under the config's state dir.
const toldFileName = "delegation-told.json"

// delegationContext serves the delegation policy hooks add to a bridged
// agent's context (see contextFor) and remembers what each session was told.
type delegationContext struct {
	source func(agent string) bridge.DelegationState
	told   *toldStore
	now    func() time.Time

	// mu makes one hook's read-decide-record atomic.
	mu sync.Mutex
}

// contextHook is what the SessionStart and UserPromptSubmit hooks send.
type contextHook struct {
	Event     string `json:"hook_event_name"`
	Source    string `json:"source"`
	SessionID string `json:"session_id"`
	AgentID   string `json:"agent_id"`
}

// contextFor is the context the hook's session should be told now ("" for
// none), recording it as told. A failure to persist is logged, not fatal: the
// cost is one repeated injection.
func (d *delegationContext) contextFor(agent string, h contextHook) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	told, wasTold := d.told.Get(agent, h.SessionID)
	var prior *delegationTold
	if wasTold {
		prior = &told
	}
	text, next := contextFor(h.Event, h.Source, d.source(agent), prior, d.now())
	if !wasTold || next != told {
		if err := d.told.Put(agent, h.SessionID, next); err != nil {
			fmt.Fprintf(os.Stderr, "delegation: %v\n", err)
		}
	}
	return text
}

// newDelegationContext serves source's policy, keeping what sessions were
// told under the config's state directory. Nil when the config cannot be
// read: the context hooks then say nothing.
func (s *Server) newDelegationContext(source func(agent string) bridge.DelegationState) *delegationContext {
	cfg, err := s.loadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "delegation: no told state: %v\n", err)
		return nil
	}
	return &delegationContext{
		source: source,
		told:   newToldStore(filepath.Join(cfg.StatePath(), toldFileName), time.Now),
		now:    time.Now,
	}
}

// agentContextResponse is what `leo dispatch context` prints from.
type agentContextResponse struct {
	Context string `json:"context"`
}

// handleAPIAgentContext answers a supervised agent's SessionStart and
// UserPromptSubmit hooks (relayed by `leo dispatch context`) with the
// delegation context to add. It speaks only for a bridged launch (parity
// with the mod's prompt.compose), never inside a subagent, and accepts any
// session id with a valid token: a /clear or fork names a new one, which
// then belongs to the launch (see isAgentHookSession). Everything else is a
// 200 with no context, so the hook never retries.
// POST /api/agent/context
func (s *Server) handleAPIAgentContext(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxHookPayloadBytes))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: "reading hook payload"})
		return
	}
	var req agentHookRequest
	var hook contextHook
	if err := json.Unmarshal(raw, &req); err != nil || (len(req.Payload) > 0 && json.Unmarshal(req.Payload, &hook) != nil) {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: "invalid hook payload"})
		return
	}
	_ = encodeContext(w, s.agentContext(r.Context(), req.Token, hook))
}

// AgentContextHandler is handleAPIAgentContext without bearer auth, for the
// daemon's unix socket: the 0600 socket is the credential, the launch token in
// the body names the agent, and the kernel names the caller (see peercred).
func (s *Server) AgentContextHandler() http.Handler {
	return http.HandlerFunc(s.handleAPIAgentContext)
}

func (s *Server) agentContext(ctx context.Context, token string, hook contextHook) string {
	s.clearErroredOnSessionStart(token, hook)
	if s.attention == nil || hook.AgentID != "" || hook.SessionID == "" {
		return ""
	}
	agent, known := s.attention.AgentForToken(token)
	if !known {
		return ""
	}
	// A harness whose hooks are not per launch (codex's are home-global, and
	// child processes inherit the token) speaks for the agent only from its
	// own session. A new session id (a /clear, a new session) is announced by
	// a SessionStart, and rebinds only when the kernel says the request came
	// from the agent's own harness (over the unix socket): a child harness
	// that inherited the token, a request over TCP, and any failure to tell
	// are all refused.
	sharedHooks := s.sharesHookHome(agent)
	if sharedHooks && !s.isAgentHookSession(agent, token, hook.SessionID) {
		if hook.Event != "SessionStart" || !s.processOwned(ctx, agent) {
			return ""
		}
		s.claimSession(agent, token, hook.SessionID)
	}
	// Every launch claims its new session, bridged or not: without the
	// claim a /clear's later hooks (Stop, so Leo Chat's reply capture) are
	// dropped as another process's.
	if hook.Event == "SessionStart" && !sharedHooks {
		s.claimSession(agent, token, hook.SessionID)
	}
	return joinContext(s.delegationContextFor(agent, hook), s.briefContextFor(agent, token, hook))
}

// sharesHookHome is whether agent runs a harness whose hooks are not per
// launch, so a hook may come from another process. False when the agent does
// not resolve: such a hook is judged as a claude launch's.
func (s *Server) sharesHookHome(agent string) bool {
	if s.agentSvc == nil {
		return false
	}
	harnessName, _, ok := s.agentSvc.ResolveHandle(agent)
	return ok && harnessName != claudeHarness
}

// processOwned is whether the process the kernel says sent this request is
// agent's own harness. A request with no kernel-verified peer (TCP, a failed
// lookup) is nobody's.
func (s *Server) processOwned(ctx context.Context, agent string) bool {
	pid, ok := peercred.VerifiedPID(ctx)
	if !ok {
		return false
	}
	return s.agentOwnsProcess(ctx, agent, pid)
}

// processOwnerTimeout bounds the tmux and ps calls of one ownership check; a
// slow host fails the check (the session is then not rebound), never the hook.
const processOwnerTimeout = 2 * time.Second

// agentOwnsProcess asks tmux for the root process of agent's pane (its primary
// pane: the harness runs as that process) and takes one process-table
// snapshot, then lets procown decide.
func (s *Server) agentOwnsProcess(ctx context.Context, agent string, pid int) bool {
	ctx, cancel := context.WithTimeout(ctx, processOwnerTimeout)
	defer cancel()
	pane, err := s.agentPrimaryPane(ctx, agent)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[%s] session transition: %v\n", agent, err)
		return false
	}
	out, err := s.execCommandContext(ctx, s.tmuxPath(), tmux.Args("display-message", "-p", "-t", pane, "#{pane_pid}")...).Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "[%s] session transition: pane pid: %v\n", agent, err)
		return false
	}
	root, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		fmt.Fprintf(os.Stderr, "[%s] session transition: pane pid %q\n", agent, out)
		return false
	}
	table, err := s.execCommandContext(ctx, "ps", "-A", "-o", "pid=", "-o", "ppid=", "-o", "comm=").Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "[%s] session transition: ps: %v\n", agent, err)
		return false
	}
	procs, err := procown.ParsePS(table)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[%s] session transition: %v\n", agent, err)
		return false
	}
	return procown.OwnsHarness(procs, root, pid)
}

// delegationContextFor is the delegation policy context: for a bridged
// launch only, as with the mod's prompt.compose.
func (s *Server) delegationContextFor(agent string, hook contextHook) string {
	if s.delegationCtx == nil {
		return ""
	}
	if _, _, bridged := s.attention.BoundLaunch(agent); !bridged {
		return ""
	}
	return s.delegationCtx.contextFor(agent, hook)
}

// joinContext joins the non-empty context parts with a blank line.
func joinContext(parts ...string) string {
	var kept []string
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "\n\n")
}

// clearErroredOnSessionStart ends the errored attention a restart left once
// the relaunched session proves it is up: its SessionStart hook reached the
// daemon. This is the only per-launch "session is live" signal that does not
// depend on the bridge (the mod may be absent or fall back to legacy). The
// token is per launch and retired when the launch ends, so a late start from
// the old launch resolves to nothing; only errored moves (to unknown, a
// fresh launch's state), so a real needs_input, a finished turn or a failed
// turn is kept.
// A relaunch that fails never starts a session, so its errored stands.
func (s *Server) clearErroredOnSessionStart(token string, hook contextHook) {
	if s.attention == nil || hook.Event != "SessionStart" || hook.AgentID != "" {
		return
	}
	// A failed turn's errored is a live agent's: /clear or a resume
	// starting a session must not erase it.
	if cur, ok := s.attention.GetByToken(token); ok && cur.TurnFailed() {
		return
	}
	s.attention.SetByToken(token, observe.AttentionUnknown, observe.AttentionErrored)
}

func encodeContext(w http.ResponseWriter, context string) error {
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(agentContextResponse{Context: context})
}

// claimSession records sessionID, durably, as the session the launch holding
// token is in now, so hooks keep being the agent's across a daemon restart
// that adopts the session. A failure is logged, not fatal: the cost is that
// the new session's hooks are dropped until its next SessionStart.
func (s *Server) claimSession(agent, token, sessionID string) {
	home, ok := s.homePath()
	if !ok {
		return
	}
	if err := agentstore.SetClaimedSession(home, agent, token, sessionID); err != nil {
		fmt.Fprintf(os.Stderr, "[%s] recording claimed session: %v\n", agent, err)
	}
}

// sessionClaimedBy returns the session agent's launch holding token last
// announced, "" if none.
func (s *Server) sessionClaimedBy(agent, token string) string {
	home, ok := s.homePath()
	if !ok {
		return ""
	}
	return agentstore.ClaimedSession(home, agent, token)
}

func (s *Server) homePath() (string, bool) {
	cfg, err := s.loadConfig()
	if err != nil {
		return "", false
	}
	return cfg.HomePath, true
}
