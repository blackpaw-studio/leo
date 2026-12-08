package procreap

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const (
	// DefaultReapGrace is how long a SIGTERMed process gets to exit before
	// SIGKILL.
	DefaultReapGrace = 3 * time.Second
	// DefaultReapPoll is how often the reaper re-checks the survivors.
	DefaultReapPoll = 100 * time.Millisecond
)

// Result is one process the reaper signalled and the last signal it sent.
type Result struct {
	PID    int
	Exe    string
	Signal syscall.Signal
}

// Reaper terminates the processes running from inside a directory. Every
// field is a seam; New fills the OS defaults.
type Reaper struct {
	Lister Lister
	Signal func(pid int, sig syscall.Signal) error
	// Grace is the wait between SIGTERM and SIGKILL, polled every Poll
	// through Sleep.
	Grace, Poll time.Duration
	Sleep       func(time.Duration)
	// Now is the wall clock the grace deadline is measured on; nil means
	// time.Now.
	Now func() time.Time
	// Logf receives one line per kill and per error, without a newline.
	Logf func(format string, args ...any)
	// Self lists pids that must never be signalled (the daemon and its
	// parent); SelfExe is the daemon's resolved executable, whose every
	// process is spared.
	Self    func() []int
	SelfExe string
}

// Reap sends SIGTERM to every process whose executable is inside worktree,
// then SIGKILL to those still running after Grace. It never returns an
// error: a failure is logged and the caller carries on. label names the
// dispatch in log lines.
func (r *Reaper) Reap(label, worktree string) []Result {
	if !reapablePath(worktree) {
		r.logf("dispatch %s: refusing to reap %q: not an absolute non-root path", label, worktree)
		return nil
	}
	roots := Roots(worktree)
	if len(roots) == 0 {
		return nil
	}
	procs, err := r.Lister.List()
	if err != nil {
		r.logf("dispatch %s: reaping %s: listing processes: %v", label, worktree, err)
		return nil
	}
	var results []Result
	for _, p := range r.targets(procs, roots) {
		if r.send(label, p, syscall.SIGTERM) {
			results = append(results, Result{PID: p.PID, Exe: p.Exe, Signal: syscall.SIGTERM})
		}
	}
	if len(results) == 0 {
		return nil
	}
	for _, p := range r.survivors(results, roots) {
		if r.send(label, p, syscall.SIGKILL) {
			for i := range results {
				if results[i].PID == p.PID {
					results[i].Signal = syscall.SIGKILL
				}
			}
		}
	}
	return results
}

// reapablePath reports whether path is specific enough to reap under: an
// absolute path other than the filesystem root. Anything looser could match
// every process on the machine.
func reapablePath(path string) bool {
	clean := filepath.Clean(path)
	return path != "" && filepath.IsAbs(clean) && clean != filepath.Dir(clean)
}

// survivors waits until a wall-clock deadline of Grace for the signalled
// processes to exit and returns those still running from inside the roots.
// A pid now running something else (reuse) is not a survivor. The deadline
// is real elapsed time, so a slow lister cannot stretch the wait.
func (r *Reaper) survivors(signalled []Result, roots []string) []Proc {
	deadline := r.now().Add(r.Grace)
	for {
		procs, err := r.Lister.List()
		if err != nil {
			r.logf("reaping: re-listing processes: %v", err)
			return nil
		}
		alive := r.stillRunning(procs, signalled, roots)
		if len(alive) == 0 || !r.now().Before(deadline) {
			return alive
		}
		r.Sleep(r.Poll)
	}
}

func (r *Reaper) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Reaper) stillRunning(procs []Proc, signalled []Result, roots []string) []Proc {
	want := make(map[int]bool, len(signalled))
	for _, s := range signalled {
		want[s.PID] = true
	}
	var alive []Proc
	for _, p := range r.targets(procs, roots) {
		if want[p.PID] {
			alive = append(alive, p)
		}
	}
	return alive
}

// targets returns the listed processes inside the roots that are not
// protected.
func (r *Reaper) targets(procs []Proc, roots []string) []Proc {
	protected := map[int]bool{}
	for _, pid := range r.Self() {
		protected[pid] = true
	}
	var selfRoots []string
	if r.SelfExe != "" {
		selfRoots = Roots(r.SelfExe) // once per pass, not once per process
	}
	var out []Proc
	for _, p := range procs {
		if p.PID <= 1 || protected[p.PID] || !Matches(p.Exe, roots) || Matches(p.Exe, selfRoots) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// send signals p and reports whether the signal was delivered. A process
// that is gone or not ours to signal is skipped quietly.
func (r *Reaper) send(label string, p Proc, sig syscall.Signal) bool {
	err := r.Signal(p.PID, sig)
	switch {
	case err == nil:
		r.logf("dispatch %s: reaped pid %d %s (%s)", label, p.PID, p.Exe, signalName(sig))
		return true
	case errors.Is(err, syscall.ESRCH), errors.Is(err, syscall.EPERM):
		return false
	default:
		r.logf("dispatch %s: signalling pid %d %s: %v", label, p.PID, p.Exe, err)
		return false
	}
}

func signalName(sig syscall.Signal) string {
	if sig == syscall.SIGKILL {
		return "SIGKILL"
	}
	return "SIGTERM"
}

func (r *Reaper) logf(format string, args ...any) {
	if r.Logf != nil {
		r.Logf(format, args...)
	}
}

// New returns a Reaper wired to the host OS: a real process lister, kill(2),
// the default grace, and the daemon's own pids and executable spared. A nil
// logf logs to stderr.
func New(logf func(format string, args ...any)) *Reaper {
	if logf == nil {
		logf = stderrLogf
	}
	exe, _ := os.Executable()
	return &Reaper{
		Lister: newLister(),
		Signal: func(pid int, sig syscall.Signal) error { return syscall.Kill(pid, sig) },
		Grace:  DefaultReapGrace,
		Poll:   DefaultReapPoll,
		Sleep:  time.Sleep,
		Now:    time.Now,
		Logf:   logf,
		Self:   func() []int { return []int{os.Getpid(), os.Getppid()} },
		SelfExe: func() string {
			if resolved, err := filepath.EvalSymlinks(exe); err == nil {
				return resolved
			}
			return exe
		}(),
	}
}

// stderrLogf is the default log sink, matching the dispatcher's stderr lines.
func stderrLogf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
}
