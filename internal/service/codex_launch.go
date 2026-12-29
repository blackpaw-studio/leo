package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/blackpaw-studio/leo/internal/agent"
	"github.com/blackpaw-studio/leo/internal/codexapp"
	"github.com/blackpaw-studio/leo/internal/harness"
	"github.com/blackpaw-studio/leo/internal/harness/codex"
)

// codexSocketEnv carries a launch's app-server socket in its tmux session's
// environment, where the next daemon finds it to adopt the launch.
const codexSocketEnv = "LEO_CODEX_SOCKET"

// supervisorCodex is how the supervisor drives codex agents behind an
// app-server. The zero value works.
type supervisorCodex struct {
	// after is the sessions' clock; nil means time.After.
	after func(time.Duration) <-chan time.Time
	// ids opens an agent's session id store; nil means its record.
	ids func(homePath, name string) harness.SessionIDStore
	// onTurns receives every agent's turns as they are read; guarded by the
	// supervisor's mu.
	onTurns func(agent string, turns codexapp.ThreadTurns)
	// onWarning receives what the user should know about an agent; guarded
	// likewise.
	onWarning func(agent, text string)
	// spawned is closed when an agent is next started; nil while nobody waits,
	// and guarded likewise.
	spawned chan struct{}
}

func (s *Supervisor) codexIDs(name string) harness.SessionIDStore {
	if s.codex.ids != nil {
		return s.codex.ids(s.homePath, name)
	}
	return agent.NewAgentIDs(s.homePath, name)
}

// usesCodexAppServer reports whether an agent's launches run behind an
// app-server, by the marker its harness options left in its env.
func usesCodexAppServer(harnessName string, env map[string]string) bool {
	return harnessName == "codex" && env[codex.AppServerEnv] == "1"
}

func codexStateDir(homePath string) string { return filepath.Join(homePath, "state", "codex") }

// codexLaunches lists the launches that have files in the state directory.
// Taken before this daemon starts any agent, it is what earlier ones left.
func (s *Supervisor) codexLaunches() []codexapp.Launch {
	dir := codexStateDir(s.homePath)
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(os.Stderr, "listing codex launches: %v\n", err)
	}
	var launches []codexapp.Launch
	for _, entry := range entries {
		id, _, _ := strings.Cut(entry.Name(), ".")
		launch, err := codexapp.LaunchFromSocket(dir, filepath.Join(dir, id+".sock"))
		if err != nil || slices.Contains(launches, launch) {
			continue
		}
		// A lone lock file may belong to a wrapper that is about to take it.
		if path := filepath.Join(dir, entry.Name()); path == launch.Socket() || path == launch.StatusPath() {
			launches = append(launches, launch)
		}
	}
	return launches
}

// sweepCodexLaunches removes those of launches whose wrapper is gone. It must
// not be given one of this daemon's own: a direct launch holds no lock either,
// and its session would never learn why it is direct.
func (s *Supervisor) sweepCodexLaunches(ctx context.Context, launches []codexapp.Launch) {
	for _, launch := range launches {
		if ctx.Err() != nil {
			return
		}
		lock, err := launch.Lock()
		if errors.Is(err, codexapp.ErrLocked) {
			continue
		}
		if err == nil {
			_ = lock.Close() // nobody else takes a launch that has run
			err = codexapp.Reap(ctx, launch)
		}
		if err != nil && ctx.Err() == nil {
			fmt.Fprintf(os.Stderr, "removing a dead codex launch: %v\n", err)
		}
	}
}

// planCodexLaunch prepares the app-server side of id's next launch. nil means
// the launch runs codex as it would without one: the setting is off, or there
// is no usable socket path.
//
// args is the codex argv the launch will run in workspace.
func (s *Supervisor) planCodexLaunch(id *procIdentity, workspace string, args []string) *codexRun {
	if id.codex == nil {
		return nil
	}
	launch, err := codexapp.NewLaunch(codexStateDir(s.homePath))
	if err != nil {
		fmt.Fprintf(os.Stderr, "[%s] warning: running codex without an app-server: %v\n", id.Name(), err)
		id.codex.put(nil, errCodexDirect)
		return nil
	}
	run := s.newCodexRun(id, launch, false)
	run.check = s.policyCheck(id, run, workspace, askedCodexPolicy(args))
	if !id.codex.put(run, nil) {
		run.close()
		return nil
	}
	return run
}

// adoptCodexLaunch takes over the app-server of a session an earlier daemon
// launched. nil means it has none leo can use.
func (s *Supervisor) adoptCodexLaunch(tmuxPath, session string, id *procIdentity) *codexRun {
	if id.codex == nil {
		return nil
	}
	var launch codexapp.Launch
	socket, ok := tmuxSessionEnv(tmuxPath, session, codexSocketEnv)
	if ok {
		var err error
		if launch, err = codexapp.LaunchFromSocket(codexStateDir(s.homePath), socket); err != nil {
			// The error quotes the variable's value, so it is not logged.
			fmt.Fprintf(os.Stderr, "[%s] warning: %s is not one of leo's sockets; delivering without the app-server\n", id.Name(), codexSocketEnv)
			ok = false
		}
	}
	if !ok {
		id.codex.put(nil, errCodexDirect)
		return nil
	}
	run := s.newCodexRun(id, launch, true)
	if !id.codex.put(run, nil) {
		run.close()
		return nil
	}
	return run
}

func (s *Supervisor) newCodexRun(id *procIdentity, launch codexapp.Launch, adopted bool) *codexRun {
	ctx, cancel := context.WithCancel(context.Background())
	run := &codexRun{
		launch: launch, ctx: ctx, cancel: cancel,
		used: make(chan struct{}), tookTurn: make(chan struct{}), checked: make(chan struct{}),
	}
	sawUse := sync.OnceFunc(func() { close(run.used) })
	sawTurn := sync.OnceFunc(func() { close(run.tookTurn) })
	started := time.Now().Unix()
	seen := func(c codexapp.Current) {
		s.storeCodexThread(id, c)
		if c.Used {
			sawUse()
		}
	}
	run.session = codexapp.NewSession(launch, codexapp.Deps{
		Adopted:  adopted,
		After:    s.codex.after,
		OnThread: seen,
		// A thread's id can fail to be stored while the agent's record is
		// being written or renamed; every finished turn tries again.
		OnTurns: func(turns codexapp.ThreadTurns) {
			seen(run.session.Current())
			if slices.ContainsFunc(turns.Turns, func(t codexapp.Turn) bool { return t.StartedAt > started }) {
				sawTurn()
			}
			s.reportCodexTurns(id, turns)
		},
		Logf: func(format string, args ...any) {
			fmt.Fprintf(os.Stderr, "[%s] %s\n", id.Name(), fmt.Sprintf(format, args...))
		},
	})
	return run
}

// start follows the launch once its tmux session exists, unless it has been
// closed: close has then already waited for all it will.
func (r *codexRun) start() {
	r.starting.Lock()
	defer r.starting.Unlock()
	if r.ctx.Err() != nil {
		return
	}
	r.goWait(r.session.Run)
	if r.check != nil {
		r.goWait(r.check)
	}
}

// codexHostCommand wraps a codex command in the pane process that runs its
// app-server.
func codexHostCommand(leoBin string, launch codexapp.Launch, workspace, codexBin string, args []string) (string, []string) {
	return leoBin, append([]string{"codex-host", "--socket", launch.Socket(), "--workspace", workspace, "--", codexBin}, args...)
}

// storeCodexThread remembers the thread to resume at the next launch. Codex
// cannot resume a thread that has had no turn, so the last used one stays.
func (s *Supervisor) storeCodexThread(id *procIdentity, current codexapp.Current) {
	if !current.Used {
		return
	}
	if ids := s.codexIDs(id.Name()); ids.Get() != current.Thread {
		ids.Set(current.Thread)
	}
}

// endCodexLaunch retires id's launch once its tmux session is gone: it
// disconnects, then waits for the server to end and removes its files.
// Senders keep waiting for the next launch.
func (s *Supervisor) endCodexLaunch(id *procIdentity) { retireCodex(id, nil) }

// stopCodex is endCodexLaunch for an agent that is not coming back. It also
// waits for a launch that is already being retired.
func (s *Supervisor) stopCodex(id *procIdentity) { retireCodex(id, errCodexStopped) }

func retireCodex(id *procIdentity, next error) {
	if id == nil || id.codex == nil {
		return
	}
	slot := id.codex
	slot.reaping.Lock()
	defer slot.reaping.Unlock()
	run := slot.take(next)
	if run == nil {
		return
	}
	run.close()
	// Reap bounds itself. An error wrapping ErrLocked still cleaned up.
	if err := codexapp.Reap(context.Background(), run.launch); err != nil {
		fmt.Fprintf(os.Stderr, "[%s] warning: %v\n", id.Name(), err)
	}
}

// leaveCodex disconnects from id's launch without ending it. The supervise
// loop calls it on its way out: for a daemon shutdown, so that the next daemon
// adopts the launch, or for a stop, whose stopCodex reaps it.
func (s *Supervisor) leaveCodex(id *procIdentity) {
	if id.codex == nil {
		return
	}
	if run := id.codex.leave(); run != nil {
		run.close()
	}
}
