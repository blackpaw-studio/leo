package codexhost

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/codexapp"
)

// resumeCall is the thread/resume the fake server was asked for, if any.
func (f *fixture) resumeCall() (resumeRecord, bool) {
	f.t.Helper()
	var r resumeRecord
	data, err := os.ReadFile(filepath.Join(f.dir, "resume.json"))
	if os.IsNotExist(err) {
		return r, false
	}
	if err != nil {
		f.t.Fatal(err)
	}
	if err := json.Unmarshal(data, &r); err != nil {
		f.t.Fatal(err)
	}
	return r, true
}

// The first to resume a thread decides its model, so the wrapper must do it
// before the daemon (which waits for the status) and the TUI can.
func TestHostLoadsAResumedThreadWithTheAskedModelFirst(t *testing.T) {
	f := newFixture(t, "resume", "abc", "--model", "m1")
	t.Setenv(tuiEnv, "exit:0")
	start := f.deps.Start
	f.deps.Start = func(c Command) (Process, error) {
		if c.Args[0] != "app-server" {
			if _, ok := f.resumeCall(); !ok {
				t.Error("TUI started before the thread was loaded")
			}
		}
		return start(c)
	}
	f.run()
	f.result()

	got, ok := f.resumeCall()
	if !ok {
		t.Fatal("thread not resumed")
	}
	want := map[string]any{"threadId": "abc", "excludeTurns": true, "model": "m1"}
	if !reflect.DeepEqual(got.Params, want) {
		t.Errorf("thread/resume = %v, want %v", got.Params, want)
	}
	if got.Announced {
		t.Error("the daemon was told of the server before the thread was loaded")
	}
}

// Without an asked model the thread keeps its saved one, and a new
// or forked thread takes the server's.
func TestHostLeavesOtherThreadsToTheTUI(t *testing.T) {
	for name, args := range map[string][]string{
		"nothing asked": {"resume", "abc", "-a", "never"},
		"new thread":    {"--model", "m1"},
		"fork":          {"fork", "abc", "--model", "m1"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, args...)
			t.Setenv(tuiEnv, "exit:0")
			f.run()
			f.result()

			if got, ok := f.resumeCall(); ok {
				t.Errorf("thread/resume = %v, want none", got.Params)
			}
		})
	}
}

// The TUI shows the user why a thread cannot be resumed.
func TestHostStartsTheTUIWhenTheResumeIsRefused(t *testing.T) {
	f := newFixture(t, "resume", "abc", "--model", "m1")
	t.Setenv(serverEnv, "refuse-resume")
	t.Setenv(tuiEnv, "exit:0")
	f.run()
	if r := f.result(); r.code != 0 || r.err != nil {
		t.Fatalf("Run() = %d, %v", r.code, r.err)
	}
	f.requireNoExec()
	f.requireExited("server", "tui")
	if log := f.serverLog(); !strings.Contains(log, "refused: thread/resume") {
		t.Errorf("log = %q", log)
	}
}

func TestHostRunsDirectWhenTheServerDiesResuming(t *testing.T) {
	f := newFixture(t, "resume", "abc", "--model", "m1")
	t.Setenv(serverEnv, "die-on-resume")
	f.run()
	f.result()

	receive(t, f.execs, "exec")
	status := f.status()
	if status.Mode != codexapp.ModeDirect || !strings.Contains(status.Reason, f.launch.LogPath()) {
		t.Errorf("status = %+v, want direct naming the log", status)
	}
	if f.process("tui") != nil {
		t.Error("started a TUI")
	}
}

func TestHostSignalledWhileResumingStopsTheServerAndExits(t *testing.T) {
	f := newFixture(t, "resume", "abc", "--model", "m1")
	t.Setenv(serverEnv, "hang-on-resume")
	f.run()
	waitFor(t, "the resume", func() bool {
		_, ok := f.resumeCall()
		return ok
	})
	f.signal(syscall.SIGHUP)

	if r := f.result(); r.code != 128+int(syscall.SIGHUP) || r.err != nil {
		t.Fatalf("Run() = %d, %v; want 128+SIGHUP", r.code, r.err)
	}
	f.requireExited("server")
	f.requireNoExec()
	if f.process("tui") != nil {
		t.Error("started a TUI")
	}
}

// deadServer is a server process the test declares dead while its socket stays
// open, as when something it started holds on.
type deadServer struct {
	Process
	died chan struct{}
}

func (d deadServer) Done() <-chan struct{} { return d.died }
func (d deadServer) ExitCode() int         { return 9 }

func TestHostStopsWaitingForALoadWhenTheServerDies(t *testing.T) {
	f := newFixture(t, "resume", "abc", "--model", "m1")
	t.Setenv(serverEnv, "hang-on-resume")
	died := make(chan struct{})
	start := f.deps.Start
	f.deps.Start = func(c Command) (Process, error) {
		p, err := start(c)
		if err != nil || c.Args[0] != "app-server" {
			return p, err
		}
		return deadServer{Process: p, died: died}, nil
	}
	f.run()
	waitFor(t, "the resume", func() bool {
		_, ok := f.resumeCall()
		return ok
	})
	close(died)
	f.result()

	receive(t, f.execs, "exec")
	if got := f.status().Reason; !strings.Contains(got, "status 9") || !strings.Contains(got, f.launch.LogPath()) {
		t.Errorf("reason = %q", got)
	}
}

func TestHostRunsDirectWhenTheLoadTakesTooLong(t *testing.T) {
	f := newFixture(t, "resume", "abc", "--model", "m1")
	t.Setenv(serverEnv, "hang-on-resume")
	f.run()
	f.timer(startTimeout)
	f.timer(loadTimeout).fire <- time.Time{}
	f.result()

	receive(t, f.execs, "exec")
	status := f.status()
	if status.Mode != codexapp.ModeDirect || !strings.Contains(status.Reason, loadTimeout.String()) {
		t.Errorf("status = %+v", status)
	}
	f.requireExited("server")
}
