//go:build darwin || linux

package procreap

import (
	"bufio"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

const realGrace = 300 * time.Millisecond

// startHelper copies the running test binary into a fresh directory and
// starts the copy in helper mode. The returned channel closes when the
// process has exited (and been waited on, so it is no zombie).
func startHelper(t *testing.T, mode string) (dir string, pid int, exited <-chan struct{}) {
	t.Helper()
	dir = t.TempDir()
	// The helper is resolved so a symlinked temp root (macOS /var) is
	// exercised by the realpath match, as it is in production.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(self)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst := filepath.Join(dir, "helper")
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, src); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(dst)
	cmd.Env = append(os.Environ(), helperEnv+"="+mode)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill() // only ever our own helper
		<-done
	})
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("helper did not start: %q %v", line, err)
	}
	return dir, cmd.Process.Pid, done
}

func realReaper(t *testing.T) *Reaper {
	t.Helper()
	r := New(func(format string, args ...any) { t.Logf(format, args...) })
	r.Grace, r.Poll = realGrace, 20*time.Millisecond
	return r
}

func hasExited(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

func TestReapKillsOnlyProcessesInsideTheWorktree(t *testing.T) {
	dirA, _, doneA := startHelper(t, "sleep")
	_, pidB, doneB := startHelper(t, "sleep")

	results := realReaper(t).Reap("d-test", dirA)

	select {
	case <-doneA:
	case <-time.After(5 * time.Second):
		t.Fatal("process inside the worktree is still running")
	}
	if hasExited(doneB) {
		t.Fatal("process outside the worktree was killed")
	}
	if err := syscall.Kill(pidB, 0); err != nil {
		t.Fatalf("outside process not alive: %v", err)
	}
	if len(results) != 1 || results[0].Signal != syscall.SIGTERM {
		t.Fatalf("results = %+v, want one SIGTERM", results)
	}
}

func TestReapEscalatesToKillForProcessesIgnoringTerm(t *testing.T) {
	dirA, _, doneA := startHelper(t, "ignore-term")

	results := realReaper(t).Reap("d-test", dirA)

	select {
	case <-doneA:
	case <-time.After(5 * time.Second):
		t.Fatal("SIGTERM-ignoring process survived the reap")
	}
	if len(results) != 1 || results[0].Signal != syscall.SIGKILL {
		t.Fatalf("results = %+v, want one SIGKILL", results)
	}
}
