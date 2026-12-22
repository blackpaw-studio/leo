package web

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/blackpaw-studio/leo/internal/turns"
)

// Turn snapshot routes (docs/configuration/turn-snapshots.md): what each
// recent turn of an agent changed, and undoing the newest one. The socket
// serves the same handlers.

// Error classes of the turn routes.
const (
	CodeTurnNotFound    = "not_found"
	CodeTurnUnsupported = "unsupported"
	CodeTurnRunning     = "running"
	CodeTurnDrifted     = "drifted"
	CodeTurnNotUndoable = "not_undoable"
	CodeTurnNotRedoable = "not_redoable"
	CodeTurnPartial     = "partial"
)

// TurnsService is the store behind the turn routes; *turns.Service implements
// it.
type TurnsService interface {
	List(ctx context.Context, agent string) (turns.List, error)
	Diff(ctx context.Context, agent string, seq int) (turns.TurnDiff, error)
	Undo(ctx context.Context, agent string, seq int) (turns.Turn, error)
	Redo(ctx context.Context, agent string, seq int) (turns.Turn, error)
}

// WithTurns wires the service the turn routes serve. Without it they answer
// 503.
func WithTurns(svc TurnsService) Option {
	return func(s *Server) { s.turns = svc }
}

func (s *Server) turnsService() TurnsService { return s.turns }

// TurnsListHandler serves GET /agents/{name}/turns for the socket and /api/v1
// alike. svc returns nil when no service is attached (503).
func TurnsListHandler(svc func() TurnsService) http.HandlerFunc {
	return turnsHandler(svc, func(r *http.Request, s TurnsService) (any, error) {
		return s.List(r.Context(), r.PathValue("name"))
	})
}

// TurnDiffHandler serves GET /agents/{name}/turns/{seq}/diff.
func TurnDiffHandler(svc func() TurnsService) http.HandlerFunc {
	return turnsHandler(svc, func(r *http.Request, s TurnsService) (any, error) {
		seq, err := turnSeq(r)
		if err != nil {
			return nil, err
		}
		return s.Diff(r.Context(), r.PathValue("name"), seq)
	})
}

// TurnUndoHandler serves POST /agents/{name}/turns/{seq}/undo: 200 {turn}, or
// 409 with nothing touched.
func TurnUndoHandler(svc func() TurnsService) http.HandlerFunc {
	return turnChangeHandler(svc, TurnsService.Undo)
}

// TurnRedoHandler serves POST /agents/{name}/turns/{seq}/redo.
func TurnRedoHandler(svc func() TurnsService) http.HandlerFunc {
	return turnChangeHandler(svc, TurnsService.Redo)
}

func turnChangeHandler(svc func() TurnsService, change func(TurnsService, context.Context, string, int) (turns.Turn, error)) http.HandlerFunc {
	return turnsHandler(svc, func(r *http.Request, s TurnsService) (any, error) {
		seq, err := turnSeq(r)
		if err != nil {
			return nil, err
		}
		turn, err := change(s, r.Context(), r.PathValue("name"), seq)
		return map[string]turns.Turn{"turn": turn}, err
	})
}

func turnsHandler(svc func() TurnsService, serve func(*http.Request, TurnsService) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s := svc()
		if s == nil {
			writeJSON(w, http.StatusServiceUnavailable, apiResponse{Error: "turn snapshots not available"})
			return
		}
		data, err := serve(r, s)
		if err != nil {
			writeTurnsError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: data})
	}
}

// turnSeq is the turn a route names; anything but a number names none.
func turnSeq(r *http.Request) (int, error) {
	seq, err := strconv.Atoi(r.PathValue("seq"))
	if err != nil {
		return 0, turns.ErrNotFound
	}
	return seq, nil
}

type turnPaths struct {
	Paths []string `json:"paths"`
}

type turnReason struct {
	Reason turns.Reason `json:"reason"`
}

// writeTurnsError renders a turns error; its details go under data.
func writeTurnsError(w http.ResponseWriter, err error) {
	var (
		unsupported *turns.UnsupportedError
		drift       *turns.DriftError
		partial     *turns.PartialError
	)
	status, resp := http.StatusInternalServerError, apiResponse{Error: err.Error()}
	switch {
	case errors.As(err, &unsupported):
		status, resp.Code, resp.Data = http.StatusUnprocessableEntity, CodeTurnUnsupported, turnReason{unsupported.Reason}
	case errors.As(err, &drift):
		status, resp.Code, resp.Data = http.StatusConflict, CodeTurnDrifted, turnPaths{append([]string{}, drift.Paths...)}
	case errors.As(err, &partial):
		resp.Code, resp.Data = CodeTurnPartial, turnPaths{append([]string{}, partial.Paths...)}
	case errors.Is(err, turns.ErrNotFound):
		status, resp.Code = http.StatusNotFound, CodeTurnNotFound
	case errors.Is(err, turns.ErrRunning):
		status, resp.Code = http.StatusConflict, CodeTurnRunning
	case errors.Is(err, turns.ErrNotUndoable):
		status, resp.Code = http.StatusConflict, CodeTurnNotUndoable
	case errors.Is(err, turns.ErrNotRedoable):
		status, resp.Code = http.StatusConflict, CodeTurnNotRedoable
	}
	writeJSON(w, status, resp)
}
