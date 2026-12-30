package codexhost

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// pane is what the wrapper and its children wrote to the terminal.
func (f *fixture) pane() string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dir, "output"))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(data)
}

func (f *fixture) serverLog() string {
	f.t.Helper()
	data, err := os.ReadFile(f.launch.LogPath())
	if err != nil {
		f.t.Fatal(err)
	}
	return string(data)
}

func TestHostKeepsTheServersOutputOffThePane(t *testing.T) {
	f := newFixture(t)
	t.Setenv(tuiEnv, "hang")
	f.run()
	f.waitTUIReady()
	// An error of the wrapper's own, while the TUI has the screen.
	probe := newProbe(f)
	probe.call("fake/refuse", fakeParams{Method: "thread/read"}, nil)
	probe.status("unknown", "active")
	waitFor(t, "the wrapper's error", func() bool {
		return strings.Contains(f.serverLog(), "classify thread unknown")
	})
	f.signal(syscall.SIGHUP)
	f.result()

	for _, line := range []string{serverStdout, serverStderr} {
		if !strings.Contains(f.serverLog(), line) {
			t.Errorf("log lacks %q: %s", line, f.serverLog())
		}
	}
	if pane := f.pane(); pane != "" {
		t.Errorf("written over the TUI: %q", pane)
	}
}

func TestHostNamesTheServerLogWhenTheServerFailsToStart(t *testing.T) {
	f := newFixture(t)
	t.Setenv(serverEnv, "exit")
	f.run()
	f.result()

	if got := f.status().Reason; !strings.Contains(got, f.launch.LogPath()) {
		t.Errorf("reason = %q, want the log named", got)
	}
	if pane := f.pane(); !strings.Contains(pane, f.launch.LogPath()) || strings.Contains(pane, "unrecognized") {
		t.Errorf("pane = %q, want the log named and not copied", pane)
	}
	if log := f.serverLog(); !strings.Contains(log, "unrecognized subcommand") {
		t.Errorf("log = %q", log)
	}
}

func TestHostNamesTheServerLogWhenTheServerDiesUnderTheTUI(t *testing.T) {
	f := newFixture(t)
	t.Setenv(tuiEnv, "hang")
	f.run()
	f.waitTUIReady()

	if err := f.process("server").Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	f.result()

	if pane := f.pane(); !strings.Contains(pane, f.launch.LogPath()) {
		t.Errorf("pane = %q, want the log named", pane)
	}
}

func TestHostBoundsTheServerLog(t *testing.T) {
	f := newFixture(t)
	t.Setenv(tuiEnv, "hang")
	ticks := make(chan time.Time)
	f.deps.Every = func(time.Duration) (<-chan time.Time, func()) { return ticks, func() {} }
	f.run()
	f.waitTUIReady()

	noise, err := os.OpenFile(f.launch.LogPath(), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = noise.Close() }()
	if _, err := noise.WriteString(strings.Repeat("x", maxServerLog+1)); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the second is taken once the first has been acted on
		receive(t, sent(ticks), "the wrapper to take a tick")
	}
	if n := len(f.serverLog()); n > maxServerLog {
		t.Errorf("log is %d bytes, limit %d", n, maxServerLog)
	}
	f.signal(syscall.SIGHUP)
	f.result()
}

// sent reports once a tick has been received.
func sent(ticks chan<- time.Time) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		ticks <- time.Time{}
		close(done)
	}()
	return done
}

// An old log that will not go must not cost the new one.
func TestHostLogsTheServerWhenPruningFails(t *testing.T) {
	f := newFixture(t)
	t.Setenv(tuiEnv, "exit:0")
	dir := filepath.Dir(f.launch.LogPath())
	// A directory with something in it cannot be removed as a file.
	stuck := filepath.Join(dir, strings.Repeat("0", 16)+".log")
	if err := os.MkdirAll(filepath.Join(stuck, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(stuck, old, old); err != nil {
		t.Fatal(err)
	}
	for i := range 10 {
		newer := filepath.Join(dir, fmt.Sprintf("%016x.log", i+1))
		if err := os.WriteFile(newer, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.run()
	f.result()

	if log := f.serverLog(); !strings.Contains(log, serverStderr) || !strings.Contains(log, "prune logs") {
		t.Errorf("log = %q, want the server's output and the prune error", log)
	}
}
