package codexapp

import (
	"bufio"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/codexapp/apptest"
)

// socketSuffix is what NewLaunch adds to the directory: "/<16 hex>.sock".
const socketSuffix = 1 + 16 + len(".sock")

func newTestLaunch(t *testing.T, dir string) Launch {
	t.Helper()
	l, err := NewLaunch(dir)
	if err != nil {
		t.Fatalf("NewLaunch: %v", err)
	}
	return l
}

func dirEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func dirOfSocketLen(t *testing.T, length int) string {
	t.Helper()
	root := apptest.SocketDir(t)
	return filepath.Join(root, strings.Repeat("d", length-socketSuffix-len(root)-1))
}

func TestNewLaunchRefusesASocketPathTooLongForTheKernel(t *testing.T) {
	l, err := NewLaunch(dirOfSocketLen(t, 103))
	if err != nil {
		t.Fatalf("103 bytes refused: %v", err)
	}
	if len(l.Socket()) != 103 {
		t.Fatalf("socket is %d bytes, want 103", len(l.Socket()))
	}

	dir := dirOfSocketLen(t, 104)
	if _, err := NewLaunch(dir); !errors.Is(err, ErrSocketPathTooLong) {
		t.Errorf("104 bytes: err = %v, want ErrSocketPathTooLong", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a refused launch created %s", dir)
	}
}

func TestNewLaunchMakesTheDirectoryPrivate(t *testing.T) {
	root := apptest.SocketDir(t)
	loose := filepath.Join(root, "loose")
	if err := os.Mkdir(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{filepath.Join(root, "state", "codex"), loose} {
		a, b := newTestLaunch(t, dir), newTestLaunch(t, dir)
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Errorf("%s mode = %v, want 0700", dir, info.Mode().Perm())
		}
		if a.ID == b.ID {
			t.Error("two launches share an id")
		}
	}
}

func TestLaunchFromSocket(t *testing.T) {
	dir := apptest.SocketDir(t)
	want := newTestLaunch(t, dir)

	got, err := LaunchFromSocket(dir, want.Socket())
	if err != nil || got != want {
		t.Fatalf("LaunchFromSocket = %+v, %v; want %+v", got, err, want)
	}

	for name, socket := range map[string]string{
		"another directory": filepath.Join(apptest.SocketDir(t), want.ID+".sock"),
		"a subdirectory":    filepath.Join(dir, "x", want.ID+".sock"),
		"traversal":         dir + "/../" + want.ID + ".sock",
		"a foreign name":    filepath.Join(dir, "app.sock"),
		"not a socket":      want.StatusPath(),
		"empty":             "",
	} {
		if _, err := LaunchFromSocket(dir, socket); err == nil {
			t.Errorf("%s accepted: %q", name, socket)
		}
	}
}

func TestStatusRoundTrips(t *testing.T) {
	l := newTestLaunch(t, apptest.SocketDir(t))
	if _, err := l.ReadStatus(); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("no status yet: err = %v, want ErrNotExist", err)
	}
	for _, want := range []Status{
		{Mode: ModeDirect, Reason: "codex 0.170.0 is too old"},
		{Mode: ModeAppServer, Thread: "th-1", Used: true},
	} {
		if err := l.WriteStatus(want); err != nil {
			t.Fatalf("WriteStatus: %v", err)
		}
		got, err := l.ReadStatus()
		if err != nil || got != want {
			t.Errorf("ReadStatus = %+v, %v; want %+v", got, err, want)
		}
	}
	if names := dirEntries(t, l.Dir); len(names) != 1 {
		t.Errorf("temp files left: %v", names)
	}
}

func TestLockIsExclusive(t *testing.T) {
	l := newTestLaunch(t, apptest.SocketDir(t))
	held, err := l.Lock()
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}
	if _, err := l.Lock(); !errors.Is(err, ErrLocked) {
		t.Fatalf("second Lock = %v, want ErrLocked", err)
	}
	if err := held.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	again, err := l.Lock()
	if err != nil {
		t.Fatalf("Lock after Close: %v", err)
	}
	_ = again.Close()
}

func leaveFiles(t *testing.T, l Launch) {
	t.Helper()
	if err := l.WriteStatus(Status{Mode: ModeAppServer}); err != nil {
		t.Fatalf("WriteStatus: %v", err)
	}
	if err := os.WriteFile(l.Socket(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSweepLeavesALockedLaunchAndRemovesADeadOne(t *testing.T) {
	dir := apptest.SocketDir(t)
	live, dead := newTestLaunch(t, dir), newTestLaunch(t, dir)
	held, err := live.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	leaveFiles(t, live)
	leaveFiles(t, dead)
	if err := os.WriteFile(filepath.Join(dir, "unrelated.json"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := Sweep(testContext(t), dir); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	left := strings.Join(dirEntries(t, dir), " ")
	for _, want := range []string{live.ID + ".json", live.ID + ".lock", live.ID + ".sock", "unrelated.json"} {
		if !strings.Contains(left, want) {
			t.Errorf("Sweep removed %s; left: %s", want, left)
		}
	}
	if strings.Contains(left, dead.ID) {
		t.Errorf("dead launch survived: %s", left)
	}
}

func TestSweepOfAMissingDirectoryIsNotAnError(t *testing.T) {
	if err := Sweep(testContext(t), filepath.Join(apptest.SocketDir(t), "none")); err != nil {
		t.Errorf("Sweep = %v", err)
	}
}

func startOrphan(t *testing.T, socket string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), orphanEnv+"="+socket)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start orphan: %v", err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("orphan not ready: %q, %v", line, err)
	}
	return cmd
}

func TestReapKillsAnOrphanServerAndUnlinksItsFiles(t *testing.T) {
	dir := apptest.SocketDir(t)
	l, other := newTestLaunch(t, dir), newTestLaunch(t, dir)
	orphan := startOrphan(t, l.Socket())
	if err := l.WriteStatus(Status{Mode: ModeAppServer}); err != nil {
		t.Fatal(err)
	}
	if err := other.WriteStatus(Status{Mode: ModeAppServer}); err != nil {
		t.Fatal(err)
	}

	if err := Reap(testContext(t), l); err != nil {
		t.Fatalf("Reap: %v", err)
	}

	var exit *exec.ExitError
	if err := orphan.Wait(); !errors.As(err, &exit) {
		t.Fatalf("orphan Wait = %v, want killed", err)
	}
	if ws, ok := exit.Sys().(syscall.WaitStatus); !ok || ws.Signal() != syscall.SIGKILL {
		t.Errorf("orphan ended by %v, want SIGKILL", exit)
	}
	if names := dirEntries(t, dir); len(names) != 1 || names[0] != other.ID+".json" {
		t.Errorf("left %v, want only the other launch", names)
	}
}

func TestReapRejectsAnInvalidLaunch(t *testing.T) {
	dir := apptest.SocketDir(t)
	for _, l := range []Launch{{}, {Dir: dir}, {Dir: dir, ID: "../x"}} {
		if err := Reap(testContext(t), l); err == nil {
			t.Errorf("Reap(%+v) succeeded", l)
		}
	}
}

// fakeClock hands out the reaper's two timers and announces each poll.
type fakeClock struct {
	deadline chan time.Time
	polls    chan chan time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{deadline: make(chan time.Time, 1), polls: make(chan chan time.Time, 16)}
}

func (c *fakeClock) reaper() reaper {
	r := defaultReaper()
	r.after = func(d time.Duration) <-chan time.Time {
		if d == r.lockWait {
			return c.deadline
		}
		ch := make(chan time.Time, 1)
		c.polls <- ch
		return ch
	}
	return r
}

func TestReapWaitsForTheWrapperToReleaseItsLock(t *testing.T) {
	l := newTestLaunch(t, apptest.SocketDir(t))
	held, err := l.Lock()
	if err != nil {
		t.Fatal(err)
	}
	leaveFiles(t, l)
	clock := newFakeClock()
	done := make(chan error, 1)
	go func() { done <- clock.reaper().reap(testContext(t), l) }()

	poll := await(t, clock.polls, "first poll")
	if names := dirEntries(t, l.Dir); len(names) != 3 {
		t.Fatalf("files removed while locked: %v", names)
	}
	_ = held.Close()
	poll <- time.Time{}

	if err := await(t, done, "reap"); err != nil {
		t.Fatalf("reap: %v", err)
	}
	if names := dirEntries(t, l.Dir); len(names) != 0 {
		t.Errorf("left %v", names)
	}
}

func TestReapGivesUpOnAHeldLockAndSaysSo(t *testing.T) {
	l := newTestLaunch(t, apptest.SocketDir(t))
	held, err := l.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	leaveFiles(t, l)
	clock := newFakeClock()
	clock.deadline <- time.Time{}

	err = clock.reaper().reap(testContext(t), l)

	if !errors.Is(err, ErrLocked) {
		t.Errorf("err = %v, want ErrLocked", err)
	}
	if names := dirEntries(t, l.Dir); len(names) != 0 {
		t.Errorf("left %v", names)
	}
}

func TestReapStopsWaitingWhenCancelled(t *testing.T) {
	l := newTestLaunch(t, apptest.SocketDir(t))
	held, err := l.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	leaveFiles(t, l)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := newFakeClock().reaper().reap(ctx, l); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want Canceled", err)
	}
	if names := dirEntries(t, l.Dir); len(names) != 3 {
		t.Errorf("a cancelled reap removed files: %v", names)
	}
}
