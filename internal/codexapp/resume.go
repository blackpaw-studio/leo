package codexapp

import (
	"context"
	"fmt"
)

// Overrides replace settings a thread was saved with as it is loaded. An empty
// field is left to codex, which for a resumed thread mostly means the saved one.
type Overrides struct {
	// Model also drops the saved reasoning effort, for the server's.
	Model    string
	Approval string // an approval policy
	Sandbox  string // a sandbox mode
	Reviewer string // an approvals reviewer
	// Cwd is where commands run. The TUI's -C cannot change a loaded thread.
	Cwd string
	// WorkspaceRoots replace the saved ones, which can be writable.
	WorkspaceRoots []string
}

// ResumeThread loads thread into the server, subscribing caller to it, with o
// in place of its saved settings. It has no effect on a thread that is already
// loaded.
//
// Loading can take long, so only ctx bounds it.
func ResumeThread(ctx context.Context, conn *Conn, thread string, o Overrides) error {
	params := map[string]any{"threadId": thread, "excludeTurns": true}
	for key, value := range map[string]string{
		"model": o.Model, "approvalPolicy": o.Approval, "sandbox": o.Sandbox, "approvalsReviewer": o.Reviewer, "cwd": o.Cwd,
	} {
		if value != "" {
			params[key] = value
		}
	}
	if len(o.WorkspaceRoots) > 0 {
		params["runtimeWorkspaceRoots"] = o.WorkspaceRoots
	}
	return conn.CallUntil(ctx, "thread/resume", params, nil)
}

// DefaultSandbox is the sandbox mode a new thread in cwd gets from the server.
// Only codex knows it when the server was told none. It starts a throwaway
// thread to ask, and only ctx bounds that.
func DefaultSandbox(ctx context.Context, conn *Conn, cwd string) (string, error) {
	var res struct {
		Thread  Thread `json:"thread"`
		Sandbox struct {
			Type string `json:"type"`
		} `json:"sandbox"`
	}
	if err := conn.CallUntil(ctx, "thread/start", map[string]any{"cwd": cwd, "ephemeral": true}, &res); err != nil {
		return "", err
	}
	// Best effort: the thread is of no more use, and runs its own MCP servers.
	_ = conn.Call(ctx, "thread/unsubscribe", map[string]any{"threadId": res.Thread.ID}, nil)
	mode := SandboxMode(res.Sandbox.Type)
	if mode == "" {
		return "", fmt.Errorf("codexapp: the server's default sandbox %q is not one leo knows", res.Sandbox.Type)
	}
	return mode, nil
}

// SandboxMode names a thread's reported sandbox type in config.toml's words; ""
// for one that has none.
func SandboxMode(reported string) string {
	return map[string]string{
		"readOnly": "read-only", "workspaceWrite": "workspace-write", "dangerFullAccess": "danger-full-access",
	}[reported]
}
