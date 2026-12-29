package service

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/agent"
	"github.com/blackpaw-studio/leo/internal/agentstore"
	"github.com/blackpaw-studio/leo/internal/codexapp"
	"github.com/blackpaw-studio/leo/internal/codexapp/apptest"
	"github.com/blackpaw-studio/leo/internal/harness"
	"github.com/blackpaw-studio/leo/internal/harness/codex"
)

const codexTestAgent = "cody"

type spawnSpec = agent.SpawnRequest

// codexFixture is a supervisor over a stub tmux with one codex agent's
// record, in a home short enough for unix sockets.
type codexFixture struct {
	t       *testing.T
	sv      *Supervisor
	home    string
	tmux    string
	tmuxLog string
	codex   string // the fake codex binary on PATH
	env     map[string]string
}

// newCodexFixture seeds the stub tmux session's environment with sessionEnv.
func newCodexFixture(t *testing.T, appServer bool, sessionEnv string) *codexFixture {
	t.Helper()
	home := apptest.SocketDir(t)
	bin := t.TempDir()
	codexBin := filepath.Join(bin, "codex")
	if err := os.WriteFile(codexBin, []byte("#!/bin/sh\n"), 0o755); err != nil { // #nosec G306 -- must be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")

	origPoll, origBackoff := sessionPollInterval, initialBackoff
	sessionPollInterval, initialBackoff = 5*time.Millisecond, time.Millisecond
	t.Cleanup(func() { sessionPollInterval, initialBackoff = origPoll, origBackoff })

	f := &codexFixture{t: t, home: home, codex: codexBin, env: map[string]string{"CODEX_HOME": t.TempDir()}}
	if appServer {
		f.env[codex.AppServerEnv] = "1"
	}
	f.tmux, f.tmuxLog = statefulTmux(t, sessionEnv)
	origHas := tmuxHasSession // restored once the supervisor has stopped
	t.Cleanup(func() { tmuxHasSession = origHas })
	ctx, cancel := context.WithCancel(context.Background())
	f.sv = NewSupervisor(ctx)
	f.sv.homePath, f.sv.tmuxPath = home, f.tmux
	f.sv.reportCmd = []string{testLeoBin, "dispatch", "report"}
	f.sv.codex.after = quickPolls
	t.Cleanup(func() { cancel(); f.sv.Wait() })
	f.save(agentstore.Record{Name: codexTestAgent, Harness: "codex", Workspace: home, Env: f.env})
	return f
}

// quickPolls shrinks the session's polls and retries. Its deadlines, all of
// 5 s or more, stay real: no test should reach one.
func quickPolls(d time.Duration) <-chan time.Time {
	if d < 5*time.Second {
		d = time.Millisecond
	}
	return time.After(d)
}

func (f *codexFixture) save(rec agentstore.Record) {
	f.t.Helper()
	if err := agentstore.Save(f.home, rec); err != nil {
		f.t.Fatal(err)
	}
}

func (f *codexFixture) storedID() string {
	f.t.Helper()
	records, err := agentstore.Load(agentstore.FilePath(f.home))
	if err != nil {
		f.t.Fatal(err)
	}
	return records[codexTestAgent].SessionID
}

func (f *codexFixture) spawn(change ...func(*spawnSpec)) {
	f.t.Helper()
	spec := spawnSpec{Name: codexTestAgent, Harness: "codex", WorkDir: f.home, Env: f.env, ClaudeArgs: []string{"-a", "never", "--sandbox", "workspace-write"}}
	for _, fn := range change {
		fn(&spec)
	}
	if err := f.sv.SpawnAgent(spec); err != nil {
		f.t.Fatal(err)
	}
}

func adopting(s *spawnSpec) { s.Adopt = true }

func (f *codexFixture) stateDir() string { return filepath.Join(f.home, "state", "codex") }

// launched waits for the nth tmux launch and returns the app-server launch
// its session was given.
func (f *codexFixture) launched(n int) codexapp.Launch {
	f.t.Helper()
	line := waitForNewSessions(f.t, f.tmuxLog, n)[n-1]
	_, rest, _ := strings.Cut(line, " -e "+codexSocketEnv+"=")
	socket, _, _ := strings.Cut(rest, " ")
	launch, err := codexapp.LaunchFromSocket(f.stateDir(), socket)
	if err != nil {
		f.t.Fatal(err)
	}
	return launch
}

// newLaunch prepares a launch an earlier daemon started.
func (f *codexFixture) newLaunch() codexapp.Launch {
	f.t.Helper()
	launch, err := codexapp.NewLaunch(f.stateDir())
	if err != nil {
		f.t.Fatal(err)
	}
	return launch
}

// crash ends the launched session behind the supervisor's back. The stub
// marks a session alive after logging its launch, so it first waits for the
// call that follows one.
func (f *codexFixture) crash() {
	f.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(loggedLines(f.tmuxLog), tmuxPrimaryPaneOption) {
		if time.Now().After(deadline) {
			f.t.Fatal("the session never came up")
		}
		time.Sleep(time.Millisecond)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(f.tmux), "dead"), nil, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// fakeWrapper stands in for `leo codex-host`: it holds the launch's lock,
// serves its socket and records its status.
type fakeWrapper struct {
	srv  *apptest.Server
	lock *codexapp.Lock
}

func (f *codexFixture) wrap(launch codexapp.Launch, status codexapp.Status) *fakeWrapper {
	f.t.Helper()
	lock, err := launch.Lock()
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = lock.Close() })
	srv := apptest.Listen(f.t, launch.Socket())
	empty := func(c apptest.Call) { c.Reply(map[string]any{"data": []any{}}) }
	srv.Handle("thread/turns/list", empty)
	srv.Handle("thread/loaded/list", empty)
	srv.Handle("thread/items/list", empty)
	w := &fakeWrapper{srv: srv, lock: lock}
	w.reports(configAsAsked, threadAsAsked)
	if err := launch.WriteStatus(status); err != nil {
		f.t.Fatal(err)
	}
	return w
}

func (f *codexFixture) settled() codexapp.Mode {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	run, err := f.slot().await(ctx)
	if err != nil {
		f.t.Fatalf("waiting for the launch: %v", err)
	}
	mode, err := run.session.Settled(ctx)
	if err != nil {
		f.t.Fatalf("waiting for the session: %v", err)
	}
	return mode
}

func (f *codexFixture) slot() *codexSlot {
	f.t.Helper()
	f.sv.mu.RLock()
	defer f.sv.mu.RUnlock()
	id := f.sv.identities[codexTestAgent]
	if id == nil || id.codex == nil {
		f.t.Fatal("the agent has no app-server slot")
	}
	return id.codex
}

func usedThread(id string) codexapp.Status {
	return codexapp.Status{Mode: codexapp.ModeAppServer, Thread: id, Used: true}
}

// With the setting off, the launch is exactly what it was before app-server
// mode existed.
func TestCodexLaunchUnchangedWithoutAppServer(t *testing.T) {
	f := newCodexFixture(t, false, "")
	f.spawn()
	line := waitForNewSessions(t, f.tmuxLog, 1)[0]

	want := "-L leo new-session -d -P -F #{pane_id} -s leo-cody -c " + f.home + " -x 200 -y 50" +
		" -e CODEX_HOME=" + f.env["CODEX_HOME"]
	if !strings.HasPrefix(line, want) {
		t.Errorf("new-session = %s\nwant prefix %s", line, want)
	}
	cmd := "export PATH=" + shellQuote(os.Getenv("PATH")) + "; " + shellQuote(f.codex) + " '-a' 'never' '--sandbox' 'workspace-write'"
	if !strings.Contains(line, cmd) {
		t.Errorf("new-session = %s\nwant the command %s", line, cmd)
	}
	for _, unwanted := range []string{"codex-host", "LEO_CODEX"} {
		if strings.Contains(line, unwanted) {
			t.Errorf("new-session mentions %s: %s", unwanted, line)
		}
	}
	if entries, err := os.ReadDir(f.stateDir()); err == nil {
		t.Errorf("a launch directory was created: %v", entries)
	}
}

func TestCodexLaunchRunsTheWrapper(t *testing.T) {
	f := newCodexFixture(t, true, "")
	f.spawn()
	launch := f.launched(1)
	line := newSessionLines(f.tmuxLog)[0]
	want := shellQuote(testLeoBin) + " 'codex-host' '--socket' " + shellQuote(launch.Socket()) + " '--workspace' " + shellQuote(f.home) +
		" '--' " + shellQuote(f.codex) + " '-a' 'never' '--sandbox' 'workspace-write'"
	if !strings.Contains(line, want) {
		t.Errorf("new-session = %s\nwant the command %s", line, want)
	}
	f.wrap(launch, usedThread("t-1"))
	if mode := f.settled(); mode != codexapp.ModeAppServer {
		t.Errorf("mode = %s", mode)
	}
}

// A home too deep for a unix socket runs codex as before.
func TestCodexLaunchRunsDirectWhenTheSocketPathIsTooLong(t *testing.T) {
	f := newCodexFixture(t, true, "")
	f.sv.homePath = filepath.Join(f.home, strings.Repeat("d", codexapp.MaxSocketPath))
	f.spawn()
	line := waitForNewSessions(t, f.tmuxLog, 1)[0]
	if strings.Contains(line, "codex-host") || strings.Contains(line, codexSocketEnv) {
		t.Errorf("new-session = %s", line)
	}
	if _, err := f.slot().await(context.Background()); err != errCodexDirect {
		t.Errorf("await = %v, want errCodexDirect", err)
	}
}

func TestCodexAdoptionReusesTheSocket(t *testing.T) {
	f := newCodexFixture(t, true, "")
	launch := f.newLaunch()
	f.adoptable(launch.Socket())
	f.wrap(launch, usedThread("t-9"))
	f.spawn(adopting)
	if mode := f.settled(); mode != codexapp.ModeAppServer {
		t.Fatalf("mode = %s", mode)
	}
	run, _ := f.slot().await(context.Background())
	if run.launch != launch || run.session.Current().Thread != "t-9" {
		t.Errorf("adopted %+v on %+v", run.launch, run.session.Current())
	}
	if lines := newSessionLines(f.tmuxLog); len(lines) != 0 {
		t.Errorf("adoption launched again: %v", lines)
	}
}

// adoptable makes the stub's session alive, with socket in its environment.
func (f *codexFixture) adoptable(socket string) {
	f.t.Helper()
	dir := filepath.Dir(f.tmux)
	if err := os.WriteFile(filepath.Join(dir, "env"), []byte(codexSocketEnv+"="+socket+"\n"), 0o600); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "dead")); err != nil {
		f.t.Fatal(err)
	}
}

func TestCodexAdoptionRejectsAForeignSocket(t *testing.T) {
	f := newCodexFixture(t, true, "")
	foreign, err := codexapp.NewLaunch(filepath.Join(f.home, "elsewhere"))
	if err != nil {
		t.Fatal(err)
	}
	f.adoptable(foreign.Socket())
	f.wrap(foreign, usedThread("t-9"))
	f.spawn(adopting)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := f.slot().await(ctx); err != errCodexDirect {
		t.Errorf("await = %v, want errCodexDirect", err)
	}
}

// onKilled runs fn once the session is first seen gone, as a real wrapper
// reacts to its pane going away.
func (f *codexFixture) onKilled(fn func()) {
	var once sync.Once
	orig := tmuxHasSession
	tmuxHasSession = func(tmuxPath, session string) bool {
		alive := orig(tmuxPath, session)
		if !alive {
			once.Do(fn)
		}
		return alive
	}
}

func TestCodexStopReturnsOnceTheLaunchIsGone(t *testing.T) {
	f := newCodexFixture(t, true, "")
	launch := f.newLaunch()
	f.adoptable(launch.Socket())
	lock, err := launch.Lock()
	if err != nil {
		t.Fatal(err)
	}
	var released atomic.Bool
	f.onKilled(func() { released.Store(true); _ = lock.Close() })
	if err := launch.WriteStatus(usedThread("t-1")); err != nil {
		t.Fatal(err)
	}
	f.spawn(adopting)
	if _, err := f.slot().await(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := f.sv.StopAgent(codexTestAgent, false); err != nil {
		t.Fatal(err)
	}
	if !released.Load() {
		t.Error("stop returned before the wrapper exited")
	}
	for _, path := range []string{launch.StatusPath(), launch.LockPath(), launch.Socket()} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s survived the stop: %v", path, err)
		}
	}
}

// A daemon shutdown leaves the launch for the next daemon to adopt.
func TestCodexShutdownLeavesTheLaunch(t *testing.T) {
	f := newCodexFixture(t, true, "")
	ctx, cancel := context.WithCancel(context.Background())
	f.sv.ctx = ctx
	launch := f.newLaunch()
	f.adoptable(launch.Socket())
	f.wrap(launch, usedThread("t-1"))
	f.spawn(adopting)
	f.settled()
	slot := f.slot()
	cancel()
	f.sv.Wait()
	if _, err := slot.await(context.Background()); !errors.Is(err, errCodexStopped) {
		t.Errorf("await after a shutdown = %v, want errCodexStopped", err)
	}
	if _, err := launch.ReadStatus(); err != nil {
		t.Errorf("shutdown removed the launch: %v", err)
	}
}

// A crashed launch is reaped, and the relaunch gets files of its own.
func TestCodexCrashReapsAndRelaunches(t *testing.T) {
	f := newCodexFixture(t, true, "")
	f.spawn()
	first := f.launched(1)
	if err := first.WriteStatus(usedThread("t-1")); err != nil {
		t.Fatal(err)
	}
	f.crash()
	waitForNewSessions(t, f.tmuxLog, 2)
	if _, err := first.ReadStatus(); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the crashed launch was left behind: %v", err)
	}
	if second := f.launched(2); second == first {
		t.Error("the relaunch reused the crashed launch")
	}
}

// watchedIDs is the agent's id store, with a hook around each Set.
type watchedIDs struct {
	harness.SessionIDStore
	before func()
	after  func()
}

func (w watchedIDs) Set(id string) {
	w.before()
	w.SessionIDStore.Set(id)
	w.after()
}

func (f *codexFixture) watchIDs(before, after func()) {
	f.sv.codex.ids = func(home, name string) harness.SessionIDStore {
		return watchedIDs{SessionIDStore: agent.NewAgentIDs(home, name), before: before, after: after}
	}
}

// threadActive reports thread's first turn.
func threadActive(peer *apptest.Peer, thread string) {
	peer.Notify("thread/status/changed", map[string]any{"threadId": thread, "status": map[string]any{"type": "active"}})
}

func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

// Only a thread that has had a turn can be resumed, so only that is stored.
func TestCodexThreadIsStoredOnceUsed(t *testing.T) {
	f := newCodexFixture(t, true, "")
	stored := make(chan struct{}, 8)
	f.watchIDs(func() {}, func() { stored <- struct{}{} })
	launch := f.newLaunch()
	f.adoptable(launch.Socket())
	w := f.wrap(launch, codexapp.Status{Mode: codexapp.ModeAppServer, Thread: "t-1"})
	f.spawn(adopting)
	f.settled()
	if id := f.storedID(); id != "" {
		t.Errorf("stored %q before the thread was used", id)
	}
	threadActive(w.srv.Accept(), "t-1")
	receive(t, stored, "the used thread to be stored")
	if id := f.storedID(); id != "t-1" {
		t.Errorf("stored id = %q", id)
	}
}

// Reset clears the stored id once StopAgent has returned, so a thread report
// still being stored must finish before that, not after.
func TestCodexStopWaitsForAThreadBeingStored(t *testing.T) {
	f := newCodexFixture(t, true, "")
	launch := f.newLaunch()
	f.adoptable(launch.Socket())
	w := f.wrap(launch, codexapp.Status{Mode: codexapp.ModeAppServer, Thread: "t-1"})
	storing, killed := make(chan struct{}), make(chan struct{})
	var finished atomic.Bool
	f.watchIDs(func() {
		close(storing)
		<-killed
		for range 10_000 { // let a stop that does not wait return first
			runtime.Gosched()
		}
	}, func() { finished.Store(true) })
	f.onKilled(func() { _ = w.lock.Close(); close(killed) })
	f.spawn(adopting)
	f.settled()
	threadActive(w.srv.Accept(), "t-1")
	receive(t, storing, "the thread to be stored")
	if err := f.sv.StopAgent(codexTestAgent, false); err != nil {
		t.Fatal(err)
	}
	if !finished.Load() {
		t.Error("stop returned while the thread was still being stored")
	}
}

// The socket variable is leo's alone: neither config nor the shell the daemon
// started in may point an agent, or the next daemon, at another launch.
func TestCodexSocketEnvIsLeosAlone(t *testing.T) {
	args := strings.Join(sessionEnvArgs("tmux", ProcessSpec{Name: "a", Env: map[string]string{codexSocketEnv: "/configured"}}, nil), " ")
	if strings.Contains(args, codexSocketEnv) {
		t.Errorf("a configured socket reached the session: %s", args)
	}
	t.Setenv(codexSocketEnv, "/inherited")
	if err := scrubDispatchIdentity(); err != nil {
		t.Fatal(err)
	}
	if v, ok := os.LookupEnv(codexSocketEnv); ok {
		t.Errorf("the daemon kept an inherited socket: %s", v)
	}
}

// A stop can reach a launch between its being planned and its being followed:
// once closed it must start nothing, or close would not have waited for it.
func TestCodexLaunchStoppedBeforeItIsFollowedStartsNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var checked atomic.Bool
	run := &codexRun{
		ctx: ctx, cancel: cancel,
		session: codexapp.NewSession(codexapp.Launch{}, codexapp.Deps{}),
		check:   func(context.Context) { checked.Store(true) },
	}

	run.close()
	run.start()
	run.wg.Wait()

	if checked.Load() {
		t.Error("a closed launch was still followed")
	}
}
