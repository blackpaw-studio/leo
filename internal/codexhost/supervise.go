package codexhost

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

const (
	serverGrace = 2 * time.Second // after each SIGTERM to the server
	serverTerms = 2               // the second cuts short a turn codex is waiting out
	tuiGrace    = 2 * time.Second
)

// startTUI starts the TUI in the wrapper's process group, which is the pane's
// foreground one.
func (h *host) startTUI(tuiArgs []string) (Process, error) {
	args := []string{"--remote", "unix://" + h.spec.Socket, "-C", h.spec.Workspace,
		"-c", "check_for_update_on_startup=false"}
	return h.deps.Start(Command{
		Path:   h.spec.Codex,
		Args:   append(args, tuiArgs...),
		Stdin:  h.deps.Stdin,
		Stdout: h.deps.Stdout,
		Stderr: h.deps.Stderr,
	})
}

// supervise waits for the launch to end and returns the exit status. The TUI
// has exited when it returns; the caller still owes stopServer.
func (h *host) supervise(ctx context.Context, server Process, stopServer func(), tui Process) int {
	for {
		select {
		case <-tui.Done():
			// A server that is already gone took the TUI with it.
			if exited(server) {
				h.reportServerDeath(server)
				return exitServerDied
			}
			stopServer()
			return tui.ExitCode()
		case <-server.Done():
			h.logf("the app-server exited with status %d; ending the TUI", server.ExitCode())
			h.stopTUI(tui)
			h.reportServerDeath(server)
			return exitServerDied
		case sig := <-h.signals:
			if _, ok := stopSignal(sig); ok {
				return h.shutdown(stopServer, tui)
			}
		case <-ctx.Done():
			return h.shutdown(stopServer, tui)
		}
	}
}

// reportServerDeath says, once the TUI is off the screen, where to look.
func (h *host) reportServerDeath(server Process) {
	h.tuiOnScreen.Store(false)
	h.logf("%s", h.naming(fmt.Errorf("the app-server exited with status %d", server.ExitCode())))
}

// shutdown stops both children at once: the launch may have only seconds.
func (h *host) shutdown(stopServer func(), tui Process) int {
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		h.stopTUI(tui)
	}()
	stopServer()
	<-stopped
	return tui.ExitCode()
}

// stopTUI signals only the TUI itself: its process group is the wrapper's.
func (h *host) stopTUI(tui Process) {
	h.terminate(tui, 1, tuiGrace)
	if !exited(tui) {
		h.signalProcess(tui, syscall.SIGKILL)
	}
	<-tui.Done()
}

// stopServer ends the server and everything left in its process group, which
// after a clean exit is whatever it failed to take with it.
func (h *host) stopServer(server Process) {
	h.terminate(server, serverTerms, serverGrace)
	if err := server.KillGroup(); err != nil {
		h.logf("killing the app-server's process group: %v", err)
	}
	<-server.Done()
}

// terminate sends up to tries SIGTERMs, grace apart, until p exits.
func (h *host) terminate(p Process, tries int, grace time.Duration) {
	for range tries {
		if exited(p) {
			return
		}
		h.signalProcess(p, syscall.SIGTERM)
		select {
		case <-p.Done():
			return
		case <-h.deps.After(grace):
		}
	}
}

func (h *host) signalProcess(p Process, sig os.Signal) {
	if err := p.Signal(sig); err != nil && !errors.Is(err, os.ErrProcessDone) {
		h.logf("sending %s: %v", sig, err)
	}
}

func exited(p Process) bool {
	select {
	case <-p.Done():
		return true
	default:
		return false
	}
}
