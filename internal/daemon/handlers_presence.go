package daemon

import (
	"net/http"

	"github.com/blackpaw-studio/leo/internal/presence"
)

// Presence routes, shared by the socket and (via StartWeb) the web API.
const (
	presenceSocketList   = "/api/v1/presence"
	presenceSocketClient = "/api/v1/presence/{client_id}"
)

// WithPresence serves s on the socket's /api/v1/presence routes and, via
// StartWeb, the web API's. Without it every route answers 503.
func WithPresence(s *presence.Store) Option {
	return func(srv *Server) { srv.presence = s }
}

// registerPresenceRoutes mounts the presence routes on the socket mux. They
// are served directly, so they work with web disabled; the 0600 socket is
// the auth, as for every route on this mux.
func (s *Server) registerPresenceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("PUT "+presenceSocketList, s.presenceHandler(presence.PutHandler))
	mux.HandleFunc("GET "+presenceSocketList, s.presenceHandler(presence.ListHandler))
	mux.HandleFunc("DELETE "+presenceSocketClient, s.presenceHandler(presence.DeleteHandler))
}

// presenceHandler binds mk to the server's store, or answers 503 without one.
func (s *Server) presenceHandler(mk func(*presence.Store) http.HandlerFunc) http.HandlerFunc {
	if s.presence == nil {
		return func(w http.ResponseWriter, _ *http.Request) { presence.WriteUnavailable(w) }
	}
	return mk(s.presence)
}
