package codexhost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/codexapp"
)

func TestHostFollowsThreadsBeforeTheTUIStarts(t *testing.T) {
	f := newFixture(t, "-a", "never")
	t.Setenv(announceEnv, "thread-1")
	t.Setenv(tuiEnv, "hang")
	f.run()

	// The thread is announced once, to whoever is connected as the TUI starts.
	f.statusBecomes(codexapp.Status{Mode: codexapp.ModeAppServer, Thread: "thread-1"})

	if err := f.process("tui").Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	f.result()
	f.requireExited("server", "tui")
	f.lockIsFree()
}

func TestHostFollowsAgainAfterItsConnectionDrops(t *testing.T) {
	f := newFixture(t)
	t.Setenv(announceEnv, "thread-1")
	t.Setenv(tuiEnv, "hang")
	f.run()
	f.statusBecomes(codexapp.Status{Mode: codexapp.ModeAppServer, Thread: "thread-1"})

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	probe, err := codexapp.Dial(ctx, f.launch.Socket())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = probe.Close() }()
	call := func(method string, params, out any) {
		t.Helper()
		if err := probe.Call(ctx, method, params, out); err != nil {
			t.Fatal(err)
		}
	}
	call("fake/drop", nil, nil)
	waitFor(t, "the wrapper to reconnect", func() bool {
		var res struct{ Others int }
		call("fake/clients", nil, &res)
		return res.Others > 0
	})
	call("fake/announce", map[string]string{"threadId": "thread-2"}, nil)
	f.statusBecomes(codexapp.Status{Mode: codexapp.ModeAppServer, Thread: "thread-2"})

	f.signal(syscall.SIGHUP)
	f.result()
	f.requireExited("server", "tui")
}

func TestHostRunsSettingsOnTheServerAndAttachesTheTUI(t *testing.T) {
	f := newFixture(t, "resume", "abc", "-a", "never", "--model", "m1")
	t.Setenv(tuiEnv, "exit:0")
	f.run()
	if r := f.result(); r.code != 0 || r.err != nil {
		t.Fatalf("Run() = %d, %v", r.code, r.err)
	}

	remote := "unix://" + f.launch.Socket()
	workspace, err := filepath.EvalSymlinks(f.spec.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	server := f.invocation("server")
	wantServer := []string{"app-server", "-c", `approval_policy="never"`, "-c", `model="m1"`, "--listen", remote}
	if !reflect.DeepEqual(server.Args, wantServer) {
		t.Errorf("server args = %q, want %q", server.Args, wantServer)
	}
	serverDir, err := filepath.EvalSymlinks(server.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if serverDir != workspace {
		t.Errorf("server cwd = %q, want %q", serverDir, workspace)
	}
	wantTUI := []string{"--remote", remote, "-C", f.spec.Workspace, "-c", "check_for_update_on_startup=false", "resume", "abc"}
	if got := f.invocation("tui").Args; !reflect.DeepEqual(got, wantTUI) {
		t.Errorf("tui args = %q, want %q", got, wantTUI)
	}
	// A resumed thread is on screen without being announced.
	want := codexapp.Status{Mode: codexapp.ModeAppServer, Thread: "abc", Used: true}
	if got := f.status(); got != want {
		t.Errorf("status = %+v, want %+v", got, want)
	}
	f.requireNoExec()
	// The TUI must stay in the pane's process group to own the terminal; the
	// server must be out of it, or the pane's hangup would reach it.
	if !f.command("server").Detach {
		t.Error("server started in the pane's process group")
	}
	if f.command("tui").Detach {
		t.Error("TUI started detached from the pane's process group")
	}
}

func TestHostReturnsTheTUIExitCode(t *testing.T) {
	f := newFixture(t)
	t.Setenv(tuiEnv, "exit:7")
	f.run()
	if r := f.result(); r.code != 7 || r.err != nil {
		t.Fatalf("Run() = %d, %v; want 7", r.code, r.err)
	}
	f.requireExited("server", "tui")
	f.lockIsFree()
}

func TestHostStopsAStubbornServerStepByStep(t *testing.T) {
	f := newFixture(t)
	t.Setenv(serverEnv, "ignore-term")
	t.Setenv(tuiEnv, "exit:0")
	f.run()
	f.timer(startTimeout)

	f.event("server terminated")
	first := f.timer(serverGrace)
	if seen := f.drainEvents(); len(seen) != 0 {
		t.Fatalf("escalated before the grace period ended: %v", seen)
	}
	first.fire <- time.Time{}
	f.event("server terminated")
	second := f.timer(serverGrace)
	if seen := f.drainEvents(); len(seen) != 0 {
		t.Fatalf("escalated before the second grace period ended: %v", seen)
	}
	second.fire <- time.Time{}
	f.event("server group killed")

	if r := f.result(); r.code != 0 || r.err != nil {
		t.Fatalf("Run() = %d, %v", r.code, r.err)
	}
	f.requireExited("server", "tui")
}

func TestHostSignalsStopBothChildren(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGHUP, syscall.SIGTERM, syscall.SIGQUIT} {
		t.Run(sig.String(), func(t *testing.T) {
			f := newFixture(t)
			t.Setenv(tuiEnv, "hang")
			f.run()
			f.waitTUIReady()

			// The TUI owns SIGINT: a second send only succeeds if the first
			// left the wrapper waiting.
			f.signal(syscall.SIGINT)
			f.signal(syscall.SIGINT)
			if seen := f.drainEvents(); len(seen) != 0 {
				t.Fatalf("SIGINT signalled children: %v", seen)
			}
			f.signal(sig)

			if r := f.result(); r.code != 128+int(syscall.SIGTERM) {
				t.Fatalf("Run() = %d, %v; want the TUI's 128+SIGTERM", r.code, r.err)
			}
			seen := f.drainEvents()
			if seen["tui terminated"] != 1 || seen["server terminated"] == 0 {
				t.Errorf("events = %v", seen)
			}
			// The TUI shares the pane's process group with the wrapper.
			if seen["tui group killed"] != 0 {
				t.Errorf("killed the TUI's process group: %v", seen)
			}
			f.requireExited("server", "tui")
		})
	}
}

func TestHostKillsATUIThatIgnoresSIGTERM(t *testing.T) {
	f := newFixture(t)
	t.Setenv(tuiEnv, "ignore-term")
	f.run()
	f.waitTUIReady()
	f.timer(startTimeout)
	f.signal(syscall.SIGHUP)

	var r result
	for returned := false; !returned; {
		select {
		case timer := <-f.timers:
			timer.fire <- time.Time{}
		case r = <-f.done:
			returned = true
		case <-time.After(testTimeout):
			t.Fatal("Run did not return")
		}
	}
	if r.code != 128+int(syscall.SIGKILL) {
		t.Fatalf("Run() = %d, %v; want 128+SIGKILL", r.code, r.err)
	}
	if seen := f.drainEvents(); seen["tui killed"] != 1 {
		t.Errorf("events = %v", seen)
	}
	f.requireExited("server", "tui")
}

func TestHostEndsTheTUIWhenTheServerDies(t *testing.T) {
	f := newFixture(t)
	t.Setenv(tuiEnv, "hang")
	f.run()
	f.waitTUIReady()

	if err := f.process("server").Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}

	if r := f.result(); r.code != exitServerDied {
		t.Fatalf("Run() = %d, %v; want %d", r.code, r.err, exitServerDied)
	}
	if seen := f.drainEvents(); seen["tui terminated"] != 1 {
		t.Errorf("events = %v", seen)
	}
	f.requireExited("server", "tui")
}

func TestHostRunsDirectWhenAppServerCannotBeUsed(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		env        map[string]string
		startFires bool // the server never answers: end the wait
		wantReason string
		noServer   bool
	}{
		{name: "old version", env: map[string]string{versionEnv: "0.170.0"}, wantReason: "0.170.0"},
		{name: "unreadable version", env: map[string]string{versionEnv: "unknown"}, wantReason: "version"},
		{name: "missing subcommand", env: map[string]string{serverEnv: "exit"}, wantReason: "exited"},
		{name: "never listens", env: map[string]string{serverEnv: "nolisten"}, startFires: true, wantReason: "within"},
		{name: "unknown argument", args: []string{"--search"}, wantReason: "--search", noServer: true},
		{name: "permission flag leo does not use", args: []string{"--full-auto"}, wantReason: "--full-auto", noServer: true},
		{name: "flags codex refuses together", args: []string{"--approve-for-me", "--sandbox", "read-only"}, wantReason: "--sandbox", noServer: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := append([]string{"-c", `mcp_servers.x.env={K="hunter2"}`}, tt.args...)
			f := newFixture(t, args...)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			f.run()
			if tt.startFires {
				f.timer(startTimeout).fire <- time.Time{}
			}
			if r := f.result(); r.code != 0 || r.err != nil {
				t.Fatalf("Run() = %d, %v", r.code, r.err)
			}

			call := receive(t, f.execs, "exec")
			want := append([]string{f.spec.Codex}, args...)
			if call.path != f.spec.Codex || !reflect.DeepEqual(call.argv, want) {
				t.Errorf("exec %q %q, want today's argv %q", call.path, call.argv, want)
			}
			status := f.status()
			if status.Mode != codexapp.ModeDirect || !strings.Contains(status.Reason, tt.wantReason) {
				t.Errorf("status = %+v, want direct mentioning %q", status, tt.wantReason)
			}
			if tt.noServer {
				if f.process("server") != nil {
					t.Error("started a server")
				}
			} else {
				f.requireExited("server")
			}
			if f.process("tui") != nil {
				t.Error("started a TUI")
			}
			logged, err := os.ReadFile(filepath.Join(f.dir, "output"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(logged)+status.Reason, "hunter2") {
				t.Errorf("an argument value was logged: %s", logged)
			}
			if !strings.Contains(string(logged), tt.wantReason) {
				t.Errorf("reason not logged: %s", logged)
			}
		})
	}
}

// A held lock means another wrapper owns the launch: leave its files alone.
func TestHostRunsDirectWithoutTouchingAHeldLaunch(t *testing.T) {
	f := newFixture(t, "-a", "never")
	lock, err := f.launch.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	owner := codexapp.Status{Mode: codexapp.ModeAppServer, Thread: "theirs"}
	if err := f.launch.WriteStatus(owner); err != nil {
		t.Fatal(err)
	}
	f.run()
	f.result()

	receive(t, f.execs, "exec")
	if got := f.status(); got != owner {
		t.Errorf("status = %+v, want it untouched", got)
	}
	if f.process("server") != nil {
		t.Error("started a server")
	}
}

func TestHostSignalledWhileStartingStopsTheServerAndExits(t *testing.T) {
	f := newFixture(t)
	t.Setenv(serverEnv, "nolisten")
	f.run()
	f.signal(syscall.SIGHUP)

	if r := f.result(); r.code != 128+int(syscall.SIGHUP) || r.err != nil {
		t.Fatalf("Run() = %d, %v; want 128+SIGHUP", r.code, r.err)
	}
	f.requireExited("server")
	f.requireNoExec()
}

func TestHostCancelledWhileStartingStopsTheServer(t *testing.T) {
	f := newFixture(t)
	t.Setenv(serverEnv, "nolisten")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		code, err := Run(ctx, f.spec, f.deps)
		f.done <- result{code: code, err: err}
	}()
	f.timer(startTimeout)
	cancel()

	if r := f.result(); r.code != 128+int(syscall.SIGTERM) || r.err != nil {
		t.Fatalf("Run() = %d, %v; want 128+SIGTERM", r.code, r.err)
	}
	f.requireExited("server")
	f.requireNoExec()
}

func TestHostReportsAFailedExec(t *testing.T) {
	f := newFixture(t, "--search")
	f.deps.Exec = func(string, []string) error { return errors.New("no such file") }
	f.run()
	if r := f.result(); r.code == 0 || r.err == nil {
		t.Fatalf("Run() = %d, %v; want a failure", r.code, r.err)
	}
}

func TestHostStopsTheServerWhenTheTUICannotStart(t *testing.T) {
	f := newFixture(t)
	start := f.deps.Start
	f.deps.Start = func(c Command) (Process, error) {
		if c.Args[0] != "app-server" {
			return nil, errors.New("fork failed")
		}
		return start(c)
	}
	f.run()
	if r := f.result(); r.code == 0 || r.err == nil {
		t.Fatalf("Run() = %d, %v; want a failure", r.code, r.err)
	}
	f.requireExited("server")
	f.requireNoExec()
}
