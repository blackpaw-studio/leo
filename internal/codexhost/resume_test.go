package codexhost

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/codexapp"
)

// resumeCall is the thread/resume the fake server was asked for, if any.
func (f *fixture) resumeCall() (resumeRecord, bool) { return f.loadCall("resume") }

// loadCall is the recorded thread/start or thread/resume, if there was one.
func (f *fixture) loadCall(name string) (resumeRecord, bool) {
	f.t.Helper()
	var r resumeRecord
	data, err := os.ReadFile(filepath.Join(f.dir, name+".json"))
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

// workspace is the launch's, as codex resolves it.
func (f *fixture) workspace() string {
	f.t.Helper()
	dir, err := filepath.EvalSymlinks(f.spec.Workspace)
	if err != nil {
		f.t.Fatal(err)
	}
	return dir
}

// The first to resume a thread decides its model, so the wrapper must do it
// before the daemon (which waits for the status) and the TUI can.
func TestHostLoadsAResumedThreadFirst(t *testing.T) {
	f := newFixture(t, "resume", "abc", "-a", "never", "--sandbox", "read-only", "--model", "m1")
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
	if got.Announced {
		t.Error("the daemon was told of the server before the thread was loaded")
	}
}

// A resumed thread otherwise keeps the permissions it was saved with.
func TestHostResumesWithWhatTheLaunchAsksFor(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		sandbox string // the server's default, as it reports it
		want    map[string]any
	}{
		{name: "sandbox", args: []string{"-a", "never", "--sandbox", "read-only"},
			want: map[string]any{"approvalPolicy": "never", "sandbox": "read-only"}},
		{name: "model too", args: []string{"-a", "never", "--sandbox", "danger-full-access", "--model", "m1"},
			want: map[string]any{"approvalPolicy": "never", "sandbox": "danger-full-access", "model": "m1"}},
		{name: "approve for me", args: []string{"--approve-for-me"},
			want: map[string]any{"approvalPolicy": "on-request", "sandbox": "workspace-write", "approvalsReviewer": "auto_review"}},
		{name: "no sandbox asked", args: []string{"-a", "never"},
			want: map[string]any{"approvalPolicy": "never", "sandbox": "workspace-write"}},
		{name: "no sandbox asked, read-only default", args: []string{"-a", "never"}, sandbox: "readOnly",
			want: map[string]any{"approvalPolicy": "never", "sandbox": "read-only"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, append([]string{"resume", "abc"}, tt.args...)...)
			t.Setenv(tuiEnv, "exit:0")
			t.Setenv(sandboxEnv, tt.sandbox)
			f.run()
			f.result()

			got, ok := f.resumeCall()
			if !ok {
				t.Fatal("thread not resumed")
			}
			// Saved extra roots go too.
			tt.want["cwd"], tt.want["runtimeWorkspaceRoots"] = f.workspace(), []any{f.workspace()}
			tt.want["threadId"], tt.want["excludeTurns"] = "abc", true
			if !reflect.DeepEqual(got.Params, tt.want) {
				t.Errorf("thread/resume = %v, want %v", got.Params, tt.want)
			}
			// The server is asked only when the launch does not say.
			defaults, asked := f.loadCall("start")
			if slices.Contains(tt.args, "--sandbox") || slices.Contains(tt.args, "--approve-for-me") {
				if asked {
					t.Errorf("thread/start = %v, want none", defaults.Params)
				}
				return
			}
			want := map[string]any{"cwd": f.workspace(), "ephemeral": true}
			if !reflect.DeepEqual(defaults.Params, want) {
				t.Errorf("thread/start = %v, want %v", defaults.Params, want)
			}
		})
	}
}

// A moved agent's conversation was saved in the old workspace. A loaded thread
// keeps its cwd whatever the TUI's -C says, so the first resume must set it.
func TestHostResumesAMovedConversationInTheLaunchsWorkspace(t *testing.T) {
	f := newFixture(t, "resume", "abc", "-a", "never", "--sandbox", "workspace-write")
	t.Setenv(tuiEnv, "exit:0")
	// Codex names a directory by its resolved path.
	link := filepath.Join(t.TempDir(), "moved")
	if err := os.Symlink(f.spec.Workspace, link); err != nil {
		t.Fatal(err)
	}
	want := f.workspace()
	f.spec.Workspace = link
	f.run()
	f.result()

	got, ok := f.resumeCall()
	if !ok {
		t.Fatal("thread not resumed")
	}
	if got.Params["cwd"] != want {
		t.Errorf("cwd = %v, want %q", got.Params["cwd"], want)
	}
}

// A change made in the TUI must outlive the wrapper's reconnects.
func TestHostDoesNotResumeAgainAfterItsConnectionDrops(t *testing.T) {
	f := newFixture(t, "resume", "abc", "-a", "never")
	t.Setenv(tuiEnv, "hang")
	f.run()
	f.waitTUIReady()
	if err := os.Remove(filepath.Join(f.dir, "resume.json")); err != nil {
		t.Fatal(err)
	}
	probe := newProbe(f)
	probe.reconnect()
	probe.settled("marker")

	if got, ok := f.resumeCall(); ok {
		t.Errorf("thread/resume again = %v", got.Params)
	}
	f.signal(syscall.SIGHUP)
	f.result()
}

// A new thread takes the server's settings.
func TestHostLeavesANewThreadToTheTUI(t *testing.T) {
	f := newFixture(t, "--model", "m1")
	t.Setenv(tuiEnv, "exit:0")
	f.run()
	f.result()

	if got, ok := f.resumeCall(); ok {
		t.Errorf("thread/resume = %v", got.Params)
	}
}

// Over the app-server a fork keeps the permissions of the thread it copies,
// whatever the server was told. Run directly, codex applies the launch's.
func TestHostRunsAForkDirectly(t *testing.T) {
	f := newFixture(t, "fork", "abc", "-a", "never", "--sandbox", "read-only")
	f.run()
	f.result()

	receive(t, f.execs, "exec")
	if got := f.status(); got.Mode != codexapp.ModeDirect || !strings.Contains(got.Reason, "fork") {
		t.Errorf("status = %+v, want direct, for the fork", got)
	}
	if f.process("app-server") != nil {
		t.Error("started an app-server")
	}
}

// A thread left to the TUI would run on its saved permissions, so codex runs
// directly, where the launch's flags apply.
func TestHostRunsDirectWhenTheThreadCannotBeLoaded(t *testing.T) {
	for server, refused := range map[string]string{"refuse-resume": "thread/resume", "refuse-start": "thread/start"} {
		t.Run(server, func(t *testing.T) {
			f := newFixture(t, "resume", "abc", "-a", "never")
			t.Setenv(serverEnv, server)
			f.run()
			f.result()

			receive(t, f.execs, "exec")
			status := f.status()
			if status.Mode != codexapp.ModeDirect || !strings.Contains(status.Reason, f.launch.LogPath()) {
				t.Errorf("status = %+v, want direct naming the log", status)
			}
			// What the server says stays in its log.
			if strings.Contains(status.Reason, "refused:") {
				t.Errorf("reason copies the server: %q", status.Reason)
			}
			if log := f.serverLog(); !strings.Contains(log, "refused: "+refused) {
				t.Errorf("log = %q", log)
			}
			if f.process("tui") != nil {
				t.Error("started a TUI")
			}
		})
	}
}

func TestHostRunsDirectWithAnUnknownDefaultSandbox(t *testing.T) {
	f := newFixture(t, "resume", "abc", "-a", "never")
	t.Setenv(sandboxEnv, "externalSandbox")
	f.run()
	f.result()

	receive(t, f.execs, "exec")
	if got := f.status(); got.Mode != codexapp.ModeDirect {
		t.Errorf("status = %+v", got)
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
