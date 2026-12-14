package web

import (
	"net/http"

	"github.com/blackpaw-studio/leo/internal/presence"
)

// WithPresence serves p on /api/v1/presence. Optional; without it the routes
// answer 503.
func WithPresence(p *presence.Store) Option {
	return func(s *Server) { s.presence = p }
}

// registerPresenceRoutes mounts the presence routes behind
// requireOperatorToken: the operator or a paired device (the Mac app) may
// claim presence; the agent token may not.
func (s *Server) registerPresenceRoutes(apiMux *http.ServeMux) {
	apiMux.HandleFunc("PUT /api/v1/presence", s.requireOperatorToken(s.presenceHandler(presence.PutHandler)))
	apiMux.HandleFunc("GET /api/v1/presence", s.requireOperatorToken(s.presenceHandler(presence.ListHandler)))
	apiMux.HandleFunc("DELETE /api/v1/presence/{client_id}", s.requireOperatorToken(s.presenceHandler(presence.DeleteHandler)))
}

// presenceHandler resolves the store per request (options apply after the
// routes are registered), answering 503 without one.
func (s *Server) presenceHandler(mk func(*presence.Store) http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.presence == nil {
			presence.WriteUnavailable(w)
			return
		}
		mk(s.presence)(w, r)
	}
}
