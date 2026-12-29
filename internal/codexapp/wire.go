// Package codexapp talks to a `codex app-server` over its unix socket, and
// keeps the files that describe one launch of that server.
//
// The protocol is JSON-RPC without the "jsonrpc" member, one message per
// websocket text frame. The app-server is experimental; only codex 0.180.0
// has been verified against it.
package codexapp

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

var (
	// ErrNotSent marks a failure where the server certainly did not act: the
	// request was never written, or it was refused. Pasting the message
	// instead cannot duplicate it.
	ErrNotSent = errors.New("codexapp: not sent")
	// ErrClosed marks a call that failed because the connection is gone.
	// Without ErrNotSent beside it, the request may have been received.
	ErrClosed = errors.New("codexapp: connection closed")
)

// RPCError is an error reply from the app-server.
type RPCError struct {
	Method  string `json:"-"`
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("codexapp: %s: %s (code %d)", e.Method, e.Message, e.Code)
}

// request is a frame this client writes. A nil ID makes it a notification.
type request struct {
	ID     *int64 `json:"id,omitempty"`
	Method string `json:"method"`
	Params any    `json:"params,omitempty"`
}

// frame is a message read from the server: a reply (id), a notification
// (method) or a server-to-client request (both).
type frame struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *RPCError       `json:"error"`
}

// optedOutNotifications are the streaming deltas leo never reads.
var optedOutNotifications = []string{
	"command/exec/outputDelta",
	"item/agentMessage/delta",
	"item/commandExecution/outputDelta",
	"item/fileChange/outputDelta",
	"item/plan/delta",
	"item/reasoning/summaryTextDelta",
	"item/reasoning/textDelta",
	"process/outputDelta",
	"thread/realtime/item/transcript/delta",
	"thread/realtime/outputAudio/delta",
	"thread/realtime/transcript/delta",
	"thread/sample/textDelta",
}

func initializeParams() map[string]any {
	return map[string]any{
		"clientInfo": map[string]string{"name": "leo", "title": "Leo", "version": "1"},
		"capabilities": map[string]any{
			"experimentalApi":           true,
			"requestAttestation":        false,
			"optOutNotificationMethods": optedOutNotifications,
		},
	}
}

// versionFromUserAgent reads the server version out of the initialize reply,
// shaped "<client name>/<version> (<platform>) …". It returns "" when the
// string has another shape.
func versionFromUserAgent(userAgent string) string {
	_, rest, found := strings.Cut(userAgent, "/")
	if !found {
		return ""
	}
	version, _, _ := strings.Cut(rest, " ")
	return version
}
