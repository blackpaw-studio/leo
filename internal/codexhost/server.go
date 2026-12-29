package codexhost

import (
	"context"
	"fmt"
	"syscall"
	"time"

	"github.com/blackpaw-studio/leo/internal/codexapp"
	"github.com/blackpaw-studio/leo/internal/harness/codex"
)

const (
	startTimeout = 10 * time.Second // to listen and answer initialize
	dialPoll     = 50 * time.Millisecond
)

// signalled reports that a signal ended the startup.
type signalled struct{ signal syscall.Signal }

func (s signalled) Error() string { return "stopped by " + s.signal.String() }

// startServer starts the app-server in its own session, so that neither the
// pane's hangup nor the TUI's job control reaches it.
func (h *host) startServer(args []string) (Process, error) {
	argv := append([]string{"app-server"}, args...)
	server, err := h.deps.Start(Command{
		Path:   h.spec.Codex,
		Args:   append(argv, "--listen", "unix://"+h.spec.Socket),
		Dir:    h.spec.Workspace,
		Stdout: h.deps.Stderr,
		Stderr: h.deps.Stderr,
		Detach: true,
	})
	if err != nil {
		return nil, fmt.Errorf("starting the app-server: %w", err)
	}
	return server, nil
}

type dialResult struct {
	conn *codexapp.Conn
	err  error
}

// connect waits for the server to accept a connection and checks its version.
// It gives up after startTimeout, when the server exits, or on a signal.
func (h *host) connect(ctx context.Context, server Process) (*codexapp.Conn, error) {
	dialCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan dialResult, 1)
	go func() { results <- h.dialUntilUp(dialCtx) }()
	deadline := h.deps.After(startTimeout)

	var failure error
	for failure == nil {
		select {
		case r := <-results:
			// Dialling only gives up when ctx ends.
			if r.err != nil {
				return nil, signalled{syscall.SIGTERM}
			}
			return checkVersion(r.conn)
		case <-deadline:
			failure = fmt.Errorf("the app-server accepted no connection within %s", startTimeout)
		case <-server.Done():
			failure = fmt.Errorf("the app-server exited with status %d before accepting a connection", server.ExitCode())
		case <-ctx.Done():
			failure = signalled{syscall.SIGTERM}
		case sig := <-h.signals:
			if s, ok := stopSignal(sig); ok {
				failure = signalled{s}
			}
		}
	}
	cancel()
	if r := <-results; r.conn != nil {
		_ = r.conn.Close()
	}
	return nil, failure
}

// dialUntilUp dials until the server listens or ctx ends.
func (h *host) dialUntilUp(ctx context.Context) dialResult {
	for {
		conn, err := codexapp.Dial(ctx, h.spec.Socket)
		if err == nil {
			return dialResult{conn: conn}
		}
		select {
		case <-ctx.Done():
			return dialResult{err: err}
		case <-h.deps.After(dialPoll):
		}
	}
}

// checkVersion closes conn unless its server is new enough.
func checkVersion(conn *codexapp.Conn) (*codexapp.Conn, error) {
	version := conn.ServerVersion()
	if supported(version) {
		return conn, nil
	}
	_ = conn.Close()
	return nil, fmt.Errorf("app-server version %q is unreadable or older than %s", version, codex.MinAppServerVersion)
}
