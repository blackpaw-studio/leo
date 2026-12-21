package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/spf13/cobra"
)

// preapproveTimeout bounds the whole hook: reading claude's payload and the
// one request to the daemon. It runs on every tool call, so it must be short;
// running out of time means "no", never "yes". A var so tests shorten it.
var preapproveTimeout = 2 * time.Second

// preapproveAllowOutput is what claude reads from a granted call: a PreToolUse
// allow, which skips the auto-mode classifier for this one call.
type preapproveAllowOutput struct {
	HookSpecificOutput struct {
		HookEventName            string `json:"hookEventName"`
		PermissionDecision       string `json:"permissionDecision"`
		PermissionDecisionReason string `json:"permissionDecisionReason"`
	} `json:"hookSpecificOutput"`
}

// newDispatchPreapproveCmd is a claude PreToolUse hook for a supervised
// agent: it asks the daemon whether the operator approved exactly this call
// in Leo Chat after auto mode denied it, and prints an allow only when the
// daemon says so (and spends the one-shot grant by asking).
//
// An allow here bypasses the classifier, hard_deny included, so the hook
// fails closed: every other outcome (no grant, an error, a bad reply, a
// timeout, running outside a supervised agent) prints nothing and exits 0,
// leaving claude's normal permission handling. It never prints an allow in a
// dispatch.
func newDispatchPreapproveCmd() *cobra.Command {
	return &cobra.Command{Use: "preapprove", Hidden: true, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		token, port := os.Getenv("LEO_ATTENTION_TOKEN"), os.Getenv("LEO_WEB_PORT")
		if os.Getenv("LEO_DISPATCH_ID") != "" || token == "" || port == "" {
			return nil
		}
		allow, err := requestPreapproval(cmd.Context(), cmd.InOrStdin(), token, port, time.Now().Add(preapproveTimeout))
		if err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "leo: preapprove: %v\n", err)
			return nil
		}
		if !allow {
			return nil
		}
		var out preapproveAllowOutput
		out.HookSpecificOutput.HookEventName = "PreToolUse"
		out.HookSpecificOutput.PermissionDecision = "allow"
		out.HookSpecificOutput.PermissionDecisionReason = "Approved in Leo Chat"
		return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
	}}
}

// requestPreapproval asks the daemon, once, whether the call in stdin has a
// live grant. deadline covers reading stdin and the request together.
func requestPreapproval(ctx context.Context, stdin io.Reader, token, port string, deadline time.Time) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, err := strconv.Atoi(port); err != nil {
		return false, fmt.Errorf("invalid LEO_WEB_PORT %q", port)
	}
	payload, err := readHookPayload(stdin, deadline)
	if err != nil {
		return false, err
	}
	body, err := json.Marshal(map[string]any{"token": token, "payload": json.RawMessage(payload)})
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:"+port+"/api/agent/preapprove", bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiToken := os.Getenv("LEO_API_TOKEN"); apiToken != "" {
		req.Header.Set("Authorization", "Bearer "+apiToken)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("daemon returned status %d", resp.StatusCode)
	}
	return decodePreapproval(io.LimitReader(resp.Body, 1<<16))
}

// decodePreapproval accepts exactly one {ok: true, data: {allow: true}}
// envelope and nothing after it as an allow. Anything else, a partial or
// ambiguous reply included, is an error or a no.
func decodePreapproval(body io.Reader) (bool, error) {
	var envelope struct {
		OK   bool `json:"ok"`
		Data struct {
			Allow bool `json:"allow"`
		} `json:"data"`
	}
	dec := json.NewDecoder(body)
	if err := dec.Decode(&envelope); err != nil {
		return false, fmt.Errorf("decode reply: %w", err)
	}
	if err := dec.Decode(&json.RawMessage{}); err != io.EOF {
		return false, fmt.Errorf("decode reply: trailing data after the reply")
	}
	if !envelope.OK {
		return false, fmt.Errorf("daemon reply is not ok")
	}
	return envelope.Data.Allow, nil
}
