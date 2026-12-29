package web

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/blackpaw-studio/leo/internal/agent"
	"github.com/blackpaw-studio/leo/internal/agentstore"
	"github.com/blackpaw-studio/leo/internal/chat"
	"github.com/blackpaw-studio/leo/internal/codexapp"
	"github.com/blackpaw-studio/leo/internal/harness"
	"github.com/blackpaw-studio/leo/internal/harness/codex"
	"github.com/blackpaw-studio/leo/internal/session"
)

// CodexRouter reaches codex agents that run behind an app-server, by agent
// name (the supervisor implements it).
type CodexRouter interface {
	// Routes reports whether the agent's launches run behind an app-server.
	Routes(name string) bool
	// Attached reports whether its current launch does: it may have fallen
	// back to running codex directly.
	Attached(name string) bool
	// Owns reports whether thread belongs to the agent's app-server.
	Owns(name, thread string) bool
	// Send gives text to the agent under id, waiting within ctx for it to
	// come up. It fails with codexapp.ErrNotSent when the message certainly
	// did not arrive, and codexapp.ErrDeliveryUnknown when it may have. An
	// agent that is down, and stays so for as long as ctx allows, also makes it
	// agent.ErrAgentNotRunning.
	Send(ctx context.Context, name, id, text string) error
	// Ready and Locate are chat.Locator's, for the named agent.
	Ready(ctx context.Context, name string) error
	Locate(ctx context.Context, name, id string) (bool, error)
	// OnTurns registers fn for every agent's turns as they are read, and has
	// them all read once now. A later call replaces fn.
	OnTurns(fn func(agent string, turns codexapp.ThreadTurns))
	// OnWarning registers fn for problems with an agent that the user should
	// act on. A later call replaces fn.
	OnWarning(fn func(agent, text string))
}

// WithCodexRouter wires the router. Without one every codex agent is pasted
// into.
func WithCodexRouter(r CodexRouter) Option {
	return func(s *Server) { s.codex = r }
}

const (
	// codexHTTPSettle is how long an HTTP request waits for a session to come
	// up. A send can take 15 s after that, within the 30 s WriteTimeout.
	codexHTTPSettle = 12 * time.Second
	// codexStartSettle is the wait with no request on the line, long enough
	// for an agent that is just being started.
	codexStartSettle = time.Minute

	codeDeliveryUnknown = "delivery_unknown"
)

// sendOverCodex sends text to agent name over its app-server, waiting up to
// settle for the session. isSettled=false means nothing was delivered and the
// caller pastes as it would without one.
func (s *Server) sendOverCodex(ctx context.Context, name, id, text string, settle time.Duration) (out controlOutcome, isSettled bool) {
	if !s.codexRoutes(name) {
		return controlOutcome{}, false
	}
	sendCtx, cancel := context.WithTimeout(ctx, settle)
	defer cancel()
	err := s.codex.Send(sendCtx, name, id, text)
	switch {
	case err == nil:
		out = controlOK(transportLegacy)
		out.overCodex = true
		return out, true
	case errors.Is(err, codexapp.ErrDeliveryUnknown):
		log.Printf("web: message to %s over its app-server: %v", strconv.Quote(name), err)
		out = controlFailed(http.StatusGatewayTimeout, transportLegacy,
			"the message to %s may have arrived; do not re-send without checking", name)
		out.code, out.overCodex = codeDeliveryUnknown, true
		return out, true
	case errors.Is(err, agent.ErrAgentNotRunning):
		// A paste would wait for the next TUI and be typed into that.
		out = controlFailed(http.StatusServiceUnavailable, transportLegacy, "agent %s is not running and did not get the message", name)
		out.agentDown = true
		return out, true
	case ctx.Err() != nil:
		return controlFailed(http.StatusServiceUnavailable, transportLegacy, "the request ended before agent %s took the message: %v", name, ctx.Err()), true
	}
	log.Printf("web: %s did not take a message over its app-server, pasting it: %v", strconv.Quote(name), err)
	return controlOutcome{}, false
}

// deliverNonClaude sends text over the agent's app-server when it runs behind
// one, and otherwise through its SessionDriver.
func (s *Server) deliverNonClaude(ctx context.Context, name, harnessName string, h harness.SessionHandle, id, text string, settle time.Duration) controlOutcome {
	if out, isSettled := s.sendOverCodex(ctx, name, id, text, settle); isSettled {
		return out
	}
	h.SessionIDTracked = s.codexAttached(name)
	return s.dispatchNonClaudeMessage(harnessName, h, text)
}

func (s *Server) codexRoutes(name string) bool { return s.codex != nil && s.codex.Routes(name) }

func (s *Server) codexAttached(name string) bool { return s.codex != nil && s.codex.Attached(name) }

func (s *Server) codexOwns(name, thread string) bool {
	return s.codex != nil && s.codex.Owns(name, thread)
}

// codexMessageID is the id a message goes under: given, when its sender chose
// one, else a new id that says who it is from: an agent, or a person when from
// is empty.
func codexMessageID(given, from string) string {
	switch {
	case given != "":
		return given
	case from == "":
		return "web-" + session.NewID()
	}
	return "agent-" + session.NewID()
}

// codexLocator returns how to ask agent name's conversation about a delivery,
// or nil when it can never be asked. Its record decides, since nothing is
// running yet when chat recovers. When that cannot be read the answer is not
// nil: asking then fails, which chat reports as unconfirmed.
func (s *Server) codexLocator(name string) chat.Locator {
	if s.codex == nil {
		return nil
	}
	locator := codexLocator{router: s.codex, agent: name}
	cfg, err := s.loadConfig()
	if err != nil {
		log.Printf("web: reading the config for %s: %v", strconv.Quote(name), err)
		return locator
	}
	records, err := agentstore.Load(agentstore.FilePath(cfg.HomePath))
	if err != nil {
		log.Printf("web: reading the agent store for %s: %v", strconv.Quote(name), err)
		return locator
	}
	if rec := records[name]; rec.Harness != "codex" || rec.Env[codex.AppServerEnv] != "1" {
		return nil
	}
	return locator
}

type codexLocator struct {
	router CodexRouter
	agent  string
}

func (l codexLocator) Ready(ctx context.Context) error { return l.router.Ready(ctx, l.agent) }
func (l codexLocator) Locate(ctx context.Context, ref string) (bool, error) {
	return l.router.Locate(ctx, l.agent, ref)
}

// chatOutcome is what a control outcome means to Leo Chat: whether the reply
// will be captured, and the delivery's error.
func chatOutcome(out controlOutcome, harnessName string) (captured bool, err error) {
	switch {
	case out.code == codeDeliveryUnknown:
		return true, fmt.Errorf("%w: %s", chat.ErrDeliveryUnknown, out.err)
	case out.err != "":
		return false, errors.New(out.err)
	}
	return out.overCodex || capturesReplies(harnessName), nil
}
