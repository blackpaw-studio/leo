// Package codexhost is what runs in a codex agent's tmux pane in app-server
// mode: it starts `codex app-server` on the launch's socket, attaches the TUI
// to it, records the thread on screen for the daemon, and takes the server
// down when the TUI ends. When the app-server cannot be used it execs codex
// exactly as leo would without one.
//
// The TUI keeps the pane's process group and owns the terminal: the wrapper
// never touches tty settings or job control.
package codexhost

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/blackpaw-studio/leo/internal/codexapp"
	"github.com/blackpaw-studio/leo/internal/harness/codex"
)

const (
	// exitServerDied is the status when the app-server ends under a running
	// TUI, so that the supervisor relaunches and resumes.
	exitServerDied = 70
	exitFailure    = 1
	exitCannotExec = 127
	exitSignalBase = 128

	// The server's log is checked every logCheckEvery and cut back once it
	// passes maxServerLog.
	maxServerLog  = 1 << 20
	logCheckEvery = 5 * time.Second
)

// Spec is one launch.
type Spec struct {
	Socket    string   // the launch socket, from codexapp.Launch.Socket
	Workspace string   // cwd of the server and of its threads
	Codex     string   // the codex binary
	Args      []string // the argv leo would give codex without an app-server
}

// Deps are the effects of Run. DefaultDeps has the real ones.
type Deps struct {
	Start func(Command) (Process, error)
	// Signals delivers SIGHUP, SIGTERM, SIGQUIT and SIGINT until the returned
	// func is called.
	Signals func() (<-chan os.Signal, func())
	After   func(time.Duration) <-chan time.Time
	// Every ticks each interval until the returned func is called.
	Every func(time.Duration) (<-chan time.Time, func())
	// Exec replaces this process with path, keeping the environment. It only
	// returns on failure.
	Exec func(path string, argv []string) error
	// Stdin and Stdout are the pane's, for the TUI. Stderr takes the TUI's
	// errors and, while it is off screen, the wrapper's messages.
	Stdin, Stdout, Stderr *os.File
}

type host struct {
	spec        Spec
	deps        Deps
	signals     <-chan os.Signal
	stopSignals func()
	log         *os.File // the server's, once opened
	tuiOnScreen atomic.Bool
}

// Run runs one launch to its end and returns the status to exit with: the
// TUI's (128+signal when one ended it), or exitServerDied. err is set only
// when codex could not be run at all.
//
// Cancelling ctx stops the launch as SIGTERM does.
func Run(ctx context.Context, spec Spec, deps Deps) (int, error) {
	signals, stop := deps.Signals()
	h := &host{spec: spec, deps: deps, signals: signals, stopSignals: sync.OnceFunc(stop)}
	// Deferred first, so it runs last: a second signal during the shutdown
	// must not kill the wrapper before the server is gone.
	defer h.stopSignals()

	launch, err := codexapp.LaunchFromSocket(filepath.Dir(spec.Socket), spec.Socket)
	if err != nil {
		return h.direct(nil, err.Error())
	}
	lock, err := launch.Lock()
	if err != nil {
		// Whoever holds it owns the launch's files.
		return h.direct(nil, err.Error())
	}
	defer func() { _ = lock.Close() }()
	return h.hosted(ctx, launch)
}

// hosted runs a launch this process owns.
func (h *host) hosted(ctx context.Context, launch codexapp.Launch) (int, error) {
	if h.spec.Workspace == "" {
		return h.direct(&launch, "no workspace")
	}
	serverArgs, tuiArgs, err := codex.SplitArgs(h.spec.Args)
	if err != nil {
		return h.direct(&launch, err.Error())
	}
	// thread/fork over the app-server keeps the source's saved permissions,
	// whatever the server or the TUI is told. The next launch resumes the copy,
	// with the launch's.
	if len(tuiArgs) > 0 && tuiArgs[0] == "fork" {
		return h.direct(&launch, "a fork run over the app-server would keep the original's permissions")
	}
	closeLog := h.openLog(launch)
	defer closeLog() // after the server has stopped
	server, err := h.startServer(serverArgs)
	if err != nil {
		return h.direct(&launch, h.naming(err))
	}
	stopServer := sync.OnceFunc(func() { h.stopServer(server) })
	defer stopServer()

	seed := resumedThread(tuiArgs)
	conn, err := h.connect(ctx, server)
	var interrupted signalled
	if errors.As(err, &interrupted) {
		return exitSignalBase + int(interrupted.signal), nil
	}
	if err == nil {
		if err = h.loadThread(ctx, server, conn, seed.Thread); err != nil {
			_ = conn.Close()
		}
	}
	if errors.As(err, &interrupted) {
		return exitSignalBase + int(interrupted.signal), nil
	}
	if err == nil {
		if err = launch.WriteStatus(appServerStatus(seed)); err != nil {
			_ = conn.Close()
		}
	}
	if err != nil {
		stopServer()
		return h.direct(&launch, h.naming(err))
	}

	// Following comes first: the TUI's thread is announced only once.
	stopFollowing := h.follow(conn, launch, seed)
	defer stopFollowing()
	h.tuiOnScreen.Store(true)
	tui, err := h.startTUI(tuiArgs)
	if err != nil {
		h.tuiOnScreen.Store(false)
		return exitFailure, fmt.Errorf("starting the codex TUI: %w", err)
	}
	return h.supervise(ctx, server, stopServer, tui), nil
}

// direct execs codex as leo would without an app-server, recording why in
// launch's status when this process owns one.
func (h *host) direct(launch *codexapp.Launch, reason string) (int, error) {
	h.logf("running codex without an app-server: %s", reason)
	if launch != nil {
		status := codexapp.Status{Mode: codexapp.ModeDirect, Reason: reason}
		if err := launch.WriteStatus(status); err != nil {
			h.logf("%v", err)
		}
	}
	// After this, signals have their default effect again; one that already
	// arrived would be lost in the exec.
	h.stopSignals()
	if sig, ok := h.pendingStop(); ok {
		return exitSignalBase + int(sig), nil
	}
	argv := append([]string{h.spec.Codex}, h.spec.Args...)
	if err := h.deps.Exec(h.spec.Codex, argv); err != nil {
		return exitCannotExec, fmt.Errorf("exec %s: %w", h.spec.Codex, err)
	}
	return 0, nil
}

func (h *host) pendingStop() (syscall.Signal, bool) {
	for {
		select {
		case sig := <-h.signals:
			if s, ok := stopSignal(sig); ok {
				return s, true
			}
		default:
			return 0, false
		}
	}
}

// stopSignal reports whether sig ends the launch. SIGINT does not: it is the
// TUI's.
func stopSignal(sig os.Signal) (syscall.Signal, bool) {
	s, ok := sig.(syscall.Signal)
	return s, ok && s != syscall.SIGINT
}
