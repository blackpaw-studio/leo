package presence

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
)

// Error codes on the wire.
const (
	CodeInvalidRequest = "invalid_request"
	CodeTooManyClients = "too_many_clients"
	// CodeUnavailable: no store is wired (see WriteUnavailable).
	CodeUnavailable = "presence_unavailable"
)

// maxBodyBytes bounds a PUT body; a claim is a few dozen bytes.
const maxBodyBytes = 4 << 10

// envelope is the daemon's shared {ok, data, error, code} response shape.
type envelope struct {
	OK    bool   `json:"ok"`
	Data  any    `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
	Code  string `json:"code,omitempty"`
}

type putRequest struct {
	ClientID string `json:"client_id"`
	Platform string `json:"platform"`
	TTLSecs  int64  `json:"ttl_s"`
}

// PutHandler serves PUT /api/v1/presence: create or refresh a claim.
// 204 on success, 400 for invalid input, 429 past the live-claim cap.
func PutHandler(s *Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req putRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, CodeInvalidRequest, "invalid presence body: "+err.Error())
			return
		}
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, CodeInvalidRequest, "invalid presence body: unexpected trailing data")
			return
		}
		switch err := s.Put(req.ClientID, req.Platform, time.Duration(req.TTLSecs)*time.Second); {
		case err == nil:
			w.WriteHeader(http.StatusNoContent)
		case errors.Is(err, ErrTooMany):
			writeError(w, http.StatusTooManyRequests, CodeTooManyClients, err.Error())
		default:
			writeError(w, http.StatusBadRequest, CodeInvalidRequest, err.Error())
		}
	}
}

// DeleteHandler serves DELETE /api/v1/presence/{client_id}: drop a claim.
// Idempotent: 204 whether or not it existed.
func DeleteHandler(s *Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.Delete(r.PathValue("client_id"))
		w.WriteHeader(http.StatusNoContent)
	}
}

// ListHandler serves GET /api/v1/presence: the live claims.
func ListHandler(s *Store) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, envelope{OK: true, Data: s.List()})
	}
}

// WriteUnavailable answers 503 for a transport with no store wired.
func WriteUnavailable(w http.ResponseWriter) {
	writeError(w, http.StatusServiceUnavailable, CodeUnavailable, "presence is not available")
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, envelope{Error: msg, Code: code})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}
