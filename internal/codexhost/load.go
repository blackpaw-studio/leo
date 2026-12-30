package codexhost

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"time"

	"github.com/blackpaw-studio/leo/internal/codexapp"
	"github.com/blackpaw-studio/leo/internal/harness/codex"
)

// loadTimeout is how long a thread may take to load: a large one, or a slow
// required MCP server, needs far more than an ordinary call. With startTimeout
// it stays under the minute a daemon's chat messages and tasks wait.
const loadTimeout = 45 * time.Second

// loadThread resumes the thread the launch opens on with the model asked
// for, as `codex resume` would apply it.
//
// Whoever resumes a thread first decides its model: a later thread/resume, the
// attached TUI's included, changes nothing. So this comes before the status
// that lets the daemon connect, and before the TUI. A model chosen in the TUI
// afterwards holds as usual.
//
// A refusal is left for the TUI to show. An error means the server is not
// usable (it died, or took longer than loadTimeout), or signalled that a signal
// ended the wait.
func (h *host) loadThread(ctx context.Context, server Process, conn *codexapp.Conn, thread string) error {
	model := codex.AskedModel(h.spec.Args)
	if thread == "" || model == "" {
		return nil
	}
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- codexapp.ResumeThread(callCtx, conn, thread, model) }()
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
				h.logf("loading the thread with the asked model: %v", err)
				return nil
			case ctx.Err() != nil:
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
