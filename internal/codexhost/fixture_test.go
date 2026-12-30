package codexhost

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/codexapp"
	"github.com/blackpaw-studio/leo/internal/codexapp/apptest"
)

// testTimeout bounds a wait on a child process, so a broken wrapper fails the
// test instead of hanging it. It is never reached on success.
const testTimeout = 20 * time.Second

type fakeTimer struct {
	d    time.Duration
	fire chan time.Time
}

type execCall struct {
	path string
	argv []string
}

type result struct {
	code int
	err  error
}

type fixture struct {
	t       *testing.T
	dir     string // where the fake codex records itself
	launch  codexapp.Launch
	spec    Spec
	deps    Deps
	signals chan os.Signal // unbuffered: a send means the wrapper is listening
	timers  chan fakeTimer // waits of a second or more, fired by the test
	events  chan string    // every signal the wrapper sends, "role signal"
	execs   chan execCall
	done    chan result

	mu       sync.Mutex
	procs    map[string]Process
	commands map[string]Command
}

func newFixture(t *testing.T, args ...string) *fixture {
	t.Helper()
	launch, err := codexapp.NewLaunch(apptest.SocketDir(t))
	if err != nil {
		t.Fatal(err)
	}
	dir, workspace := t.TempDir(), t.TempDir()
	out, err := os.Create(filepath.Join(dir, "output"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeEnv, "1")
	t.Setenv(fakeDirEnv, dir)
	// A race build otherwise waits a second before a successful exit.
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	f := &fixture{
		t: t, dir: dir, launch: launch,
		spec:    Spec{Socket: launch.Socket(), Workspace: workspace, Codex: os.Args[0], Args: args},
		signals: make(chan os.Signal), timers: make(chan fakeTimer, 16),
		events: make(chan string, 64), execs: make(chan execCall, 4), done: make(chan result, 1),
		procs: map[string]Process{}, commands: map[string]Command{},
	}
	base := DefaultDeps()
	f.deps = Deps{
		Start: func(c Command) (Process, error) {
			p, err := base.Start(c)
			if err != nil {
				return nil, err
			}
			role := "tui"
			if len(c.Args) > 0 && c.Args[0] == "app-server" {
				role = "server"
			}
			f.mu.Lock()
			f.procs[role], f.commands[role] = p, c
			f.mu.Unlock()
			return spy{Process: p, role: role, events: f.events}, nil
		},
		Signals: func() (<-chan os.Signal, func()) { return f.signals, func() {} },
		After: func(d time.Duration) <-chan time.Time {
			if d < time.Second {
				return time.After(d) // polling a real child process
			}
			timer := fakeTimer{d: d, fire: make(chan time.Time, 1)}
			f.timers <- timer
			return timer.fire
		},
		Exec: func(path string, argv []string) error {
			f.execs <- execCall{path: path, argv: argv}
			return nil
		},
		Every: func(time.Duration) (<-chan time.Time, func()) { return nil, func() {} },
		Stdin: nil, Stdout: out, Stderr: out,
	}
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, p := range f.procs {
			_ = p.Signal(syscall.SIGKILL)
		}
		_ = out.Close()
	})
	return f
}

type spy struct {
	Process
	role   string
	events chan string
}

func (s spy) Signal(sig os.Signal) error {
	s.events <- s.role + " " + sig.String()
	return s.Process.Signal(sig)
}

func (s spy) KillGroup() error {
	s.events <- s.role + " group killed"
	return s.Process.KillGroup()
}

func (f *fixture) run() {
	ctx, cancel := context.WithCancel(context.Background())
	f.t.Cleanup(cancel)
	go func() {
		code, err := Run(ctx, f.spec, f.deps)
		f.done <- result{code: code, err: err}
	}()
}

func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(testTimeout):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

// waitFor polls a condition another process brings about.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.After(testTimeout)
	for !cond() {
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for %s", what)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func (f *fixture) signal(sig os.Signal) {
	f.t.Helper()
	select {
	case f.signals <- sig:
	case <-time.After(testTimeout):
		f.t.Fatalf("wrapper never took %v", sig)
	}
}

func (f *fixture) result() result {
	f.t.Helper()
	return receive(f.t, f.done, "Run to return")
}

func (f *fixture) event(want string) {
	f.t.Helper()
	if got := receive(f.t, f.events, want); got != want {
		f.t.Fatalf("event = %q, want %q", got, want)
	}
}

// drainEvents is every signal sent so far.
func (f *fixture) drainEvents() map[string]int {
	seen := map[string]int{}
	for {
		select {
		case e := <-f.events:
			seen[e]++
		default:
			return seen
		}
	}
}

func (f *fixture) timer(want time.Duration) fakeTimer {
	f.t.Helper()
	timer := receive(f.t, f.timers, want.String()+" timer")
	if timer.d != want {
		f.t.Fatalf("timer = %s, want %s", timer.d, want)
	}
	return timer
}

func (f *fixture) process(role string) Process {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.procs[role]
}

func (f *fixture) command(role string) Command {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.commands[role]
}

func (f *fixture) waitTUIReady() {
	f.t.Helper()
	waitFor(f.t, "the TUI", func() bool {
		_, err := os.Stat(filepath.Join(f.dir, "tui.ready"))
		return err == nil
	})
}

func (f *fixture) invocation(role string) invocation {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dir, role+".json"))
	if err != nil {
		f.t.Fatal(err)
	}
	var i invocation
	if err := json.Unmarshal(data, &i); err != nil {
		f.t.Fatal(err)
	}
	return i
}

func (f *fixture) status() codexapp.Status {
	f.t.Helper()
	s, err := f.launch.ReadStatus()
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *fixture) statusBecomes(want codexapp.Status) {
	f.t.Helper()
	waitFor(f.t, "status "+want.Thread, func() bool {
		s, err := f.launch.ReadStatus()
		return err == nil && s == want
	})
}

func (f *fixture) requireExited(roles ...string) {
	f.t.Helper()
	for _, role := range roles {
		p := f.process(role)
		if p == nil {
			f.t.Fatalf("%s never started", role)
		}
		select {
		case <-p.Done():
		default:
			f.t.Errorf("%s still running after Run returned", role)
		}
	}
}

func (f *fixture) requireNoExec() {
	f.t.Helper()
	select {
	case call := <-f.execs:
		f.t.Errorf("unexpected exec of %q", call.argv)
	default:
	}
}

func (f *fixture) lockIsFree() {
	f.t.Helper()
	lock, err := f.launch.Lock()
	if errors.Is(err, codexapp.ErrLocked) {
		f.t.Fatal("launch lock still held after Run returned")
	}
	if err != nil {
		f.t.Fatal(err)
	}
	_ = lock.Close()
}
