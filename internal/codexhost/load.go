package codexhost

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"syscall"
	"time"

	"github.com/blackpaw-studio/leo/internal/codexapp"
	"github.com/blackpaw-studio/leo/internal/harness/codex"
)

// loadTimeout is how long a thread may take to load: a large one, or a slow
// required MCP server, needs far more than an ordinary call. With startTimeout
// it stays under the minute a daemon's chat messages and tasks wait.
const loadTimeout = 45 * time.Second

// loadThread resumes the thread the launch opens on with the model and
// permissions asked for, as `codex resume` would apply them. A resumed thread
// otherwise keeps those it was saved with.
//
// Whoever resumes a thread first decides these: a later thread/resume, the
// attached TUI's included, changes nothing. So this comes before the status
// that lets the daemon connect, and before the TUI. What the user changes in
// the TUI afterwards holds as usual.
//
// Any failure means codex must run directly, where its flags apply: a thread
// left to the TUI could run on looser saved permissions. It is signalled when a
// signal ended the wait.
func (h *host) loadThread(ctx context.Context, server Process, conn *codexapp.Conn, thread string) error {
	if thread == "" {
		return nil
	}
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.resumeAsAsked(callCtx, conn, thread) }()
	giveUp := func(err error) error {
		cancel()
		<-done
		return err
	}
	deadline := h.deps.After(loadTimeout)
	for {
		select {
		case err := <-done:
			var refused *codexapp.RPCError
			switch {
			case errors.As(err, &refused):
				// The server's words stay in its log.
				h.logf("loading the thread: %v", err)
				return errors.New("the app-server refused to load the thread")
			case err != nil && ctx.Err() != nil:
				return signalled{syscall.SIGTERM}
			}
			return err
		case <-server.Done():
			return giveUp(fmt.Errorf("the app-server exited with status %d while loading the thread", server.ExitCode()))
		case <-deadline:
			return giveUp(fmt.Errorf("the app-server did not load the thread within %s", loadTimeout))
		case sig := <-h.signals:
			if s, ok := stopSignal(sig); ok {
				return giveUp(signalled{s})
			}
		}
	}
}

// resumeAsAsked is the thread/resume of loadThread.
func (h *host) resumeAsAsked(ctx context.Context, conn *codexapp.Conn, thread string) error {
	workspace := h.spec.Workspace
	if resolved, err := filepath.EvalSymlinks(workspace); err == nil {
		workspace = resolved // as codex names it
	}
	permissions := codex.AskedPermissions(h.spec.Args)
	asked := codexapp.Overrides{
		Model:    codex.AskedModel(h.spec.Args),
		Approval: permissions.Approval, Sandbox: permissions.Sandbox, Reviewer: permissions.Reviewer,
		// The saved cwd is the old one once the agent has moved.
		Cwd: workspace, WorkspaceRoots: []string{workspace},
	}
	if asked.Sandbox == "" {
		// Left unsaid, the saved one would stay.
		sandbox, err := codexapp.DefaultSandbox(ctx, conn, workspace)
		if err != nil {
			return err
		}
		asked.Sandbox = sandbox
	}
	return codexapp.ResumeThread(ctx, conn, thread, asked)
}
