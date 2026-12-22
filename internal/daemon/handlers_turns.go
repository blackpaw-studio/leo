package daemon

import (
	"context"
	"net/http"
	"time"

	"github.com/blackpaw-studio/leo/internal/turns"
	"github.com/blackpaw-studio/leo/internal/web"
)

// turnsCloseTimeout bounds how long Shutdown waits for end snapshots.
const turnsCloseTimeout = 5 * time.Second

// SetTurns attaches the turn snapshot service: it follows every supervised
// agent's turn hooks, and both servers serve its routes. Must be called before
// Start; without it the routes answer 503.
func (s *Server) SetTurns(svc *turns.Service) { s.turns = svc }

// turnsService is the attached service, nil when none is.
func (s *Server) turnsService() web.TurnsService {
	if s.turns == nil {
		return nil // not a typed nil in the interface
	}
	return s.turns
}

// DispatchWork is when dispatches worked in their callers' workspaces; empty
// without a web server, which runs them.
func (s *Server) DispatchWork() []turns.Work {
	if s.webServer == nil {
		return nil
	}
	return s.webServer.DispatchWork()
}

// registerTurnRoutes mounts the turn routes on the socket mux under the web
// API's paths. The 0600 socket is the auth, as for every route on this mux.
func (s *Server) registerTurnRoutes(mux *http.ServeMux) {
	const prefix = "/api/v1/agents/{name}/turns"
	mux.HandleFunc("GET "+prefix, web.TurnsListHandler(s.turnsService))
	mux.HandleFunc("GET "+prefix+"/{seq}/diff", web.TurnDiffHandler(s.turnsService))
	mux.HandleFunc("POST "+prefix+"/{seq}/undo", web.TurnUndoHandler(s.turnsService))
	mux.HandleFunc("POST "+prefix+"/{seq}/redo", web.TurnRedoHandler(s.turnsService))
}

// observeTurnSnapshot hands a turn hook to the snapshot service.
func (s *Server) observeTurnSnapshot(agent string, turn web.AgentTurn) {
	if s.turns == nil {
		return
	}
	key := turn.PromptID
	if key == "" {
		key = turn.TurnID
	}
	s.turns.Observe(turns.Event{Agent: agent, Kind: turn.Event, Prompt: turn.Prompt, Key: key})
}

// closeTurns lets the end snapshots being taken finish.
func (s *Server) closeTurns() {
	if s.turns == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), turnsCloseTimeout)
	defer cancel()
	s.turns.Close(ctx)
}
