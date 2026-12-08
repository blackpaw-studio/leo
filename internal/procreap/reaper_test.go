package procreap

import (
	"errors"
	"fmt"
	"sync"
	"syscall"
	"testing"
	"time"
)

type fakeLister struct {
	mu    sync.Mutex
	calls int
	// snapshots[i] answers the i-th List call; the last one repeats.
	snapshots [][]Proc
	err       error
	// onList runs on every call, to model a lister that takes time.
	onList func()
}

func (f *fakeLister) List() ([]Proc, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.onList != nil {
		f.onList()
	}
	if f.err != nil {
		return nil, f.err
	}
	i := min(f.calls, len(f.snapshots)-1)
	f.calls++
	return f.snapshots[i], nil
}

type sent struct {
	pid int
	sig syscall.Signal
}

type harness struct {
	reaper *Reaper
	sent   []sent
	logs   []string
	slept  time.Duration
	// now is the fake clock; Sleep advances it.
	now time.Time
}

func newHarness(l Lister, signal func(h *harness, pid int, sig syscall.Signal) error) *harness {
	h := &harness{now: time.Unix(1_000_000, 0)}
	h.reaper = &Reaper{
		Lister: l,
		Signal: func(pid int, sig syscall.Signal) error {
			h.sent = append(h.sent, sent{pid, sig})
			if signal != nil {
				return signal(h, pid, sig)
			}
			return nil
		},
		Grace: 300 * time.Millisecond,
		Poll:  100 * time.Millisecond,
		Sleep: func(d time.Duration) { h.slept += d; h.now = h.now.Add(d) },
		Now:   func() time.Time { return h.now },
		Logf:  func(format string, args ...any) { h.logs = append(h.logs, fmt.Sprintf(format, args...)) },
		Self:  func() []int { return []int{500, 501} },
	}
	return h
}

const wt = "/wt/run-1"

func TestReapTermsOnlyMatchingProcesses(t *testing.T) {
	procs := []Proc{
		{PID: 10, Exe: wt + "/build/Leo"},
		{PID: 11, Exe: "/wt/run-10/Leo"},
		{PID: 12, Exe: "/usr/bin/tmux"},
	}
	// The matching process exits on SIGTERM.
	l := &fakeLister{snapshots: [][]Proc{procs, procs[1:]}}
	h := newHarness(l, nil)

	h.reaper.Reap("d-1", wt)

	if want := []sent{{10, syscall.SIGTERM}}; fmt.Sprint(h.sent) != fmt.Sprint(want) {
		t.Fatalf("signals = %v, want %v", h.sent, want)
	}
	if len(h.logs) != 1 || h.logs[0] != "dispatch d-1: reaped pid 10 "+wt+"/build/Leo (SIGTERM)" {
		t.Fatalf("logs = %q", h.logs)
	}
}

func TestReapNeverSignalsSelfParentInitOrDaemonExe(t *testing.T) {
	procs := []Proc{
		{PID: 0, Exe: wt + "/a"},
		{PID: 1, Exe: wt + "/launchd"},
		{PID: 500, Exe: wt + "/self"},
		{PID: 501, Exe: wt + "/parent"},
		{PID: 502, Exe: wt + "/leo-daemon"},
	}
	l := &fakeLister{snapshots: [][]Proc{procs}}
	h := newHarness(l, nil)
	h.reaper.SelfExe = wt + "/leo-daemon"

	h.reaper.Reap("d-1", wt)

	if len(h.sent) != 0 {
		t.Fatalf("signalled protected processes: %v", h.sent)
	}
}

func TestReapEscalatesToKillForSurvivors(t *testing.T) {
	stubborn := Proc{PID: 20, Exe: wt + "/stubborn"}
	l := &fakeLister{snapshots: [][]Proc{{stubborn}}} // never exits
	h := newHarness(l, nil)

	results := h.reaper.Reap("d-1", wt)

	want := []sent{{20, syscall.SIGTERM}, {20, syscall.SIGKILL}}
	if fmt.Sprint(h.sent) != fmt.Sprint(want) {
		t.Fatalf("signals = %v, want %v", h.sent, want)
	}
	if h.slept != h.reaper.Grace {
		t.Fatalf("waited %v, want the %v grace", h.slept, h.reaper.Grace)
	}
	if len(results) != 1 || results[0].Signal != syscall.SIGKILL {
		t.Fatalf("results = %+v", results)
	}
}

func TestReapSkipsKillWhenPidWasReused(t *testing.T) {
	orig := Proc{PID: 30, Exe: wt + "/old"}
	reused := Proc{PID: 30, Exe: "/usr/bin/unrelated"}
	// After the TERM the pid belongs to an unrelated process.
	l := &fakeLister{snapshots: [][]Proc{{orig}, {reused}}}
	h := newHarness(l, nil)

	h.reaper.Reap("d-1", wt)

	if want := []sent{{30, syscall.SIGTERM}}; fmt.Sprint(h.sent) != fmt.Sprint(want) {
		t.Fatalf("signals = %v, want only the TERM", h.sent)
	}
}

func TestReapStopsWaitingOnceTargetsExit(t *testing.T) {
	p := Proc{PID: 40, Exe: wt + "/quick"}
	l := &fakeLister{snapshots: [][]Proc{{p}, {p}, {}}}
	h := newHarness(l, nil)

	h.reaper.Reap("d-1", wt)

	if h.slept >= h.reaper.Grace {
		t.Fatalf("waited the full grace (%v) for a process that had exited", h.slept)
	}
	if len(h.sent) != 1 {
		t.Fatalf("signals = %v, want just the TERM", h.sent)
	}
}

func TestReapLogsListerErrorAndContinues(t *testing.T) {
	h := newHarness(&fakeLister{err: errors.New("boom")}, nil)

	if got := h.reaper.Reap("d-1", wt); len(got) != 0 {
		t.Fatalf("results = %+v, want none", got)
	}
	if len(h.logs) != 1 {
		t.Fatalf("logs = %q, want one error line", h.logs)
	}
}

func TestReapSkipsProcessesItMayNotSignal(t *testing.T) {
	procs := []Proc{{PID: 50, Exe: wt + "/root-owned"}, {PID: 51, Exe: wt + "/gone"}, {PID: 52, Exe: wt + "/ok"}}
	l := &fakeLister{snapshots: [][]Proc{procs, {}}}
	h := newHarness(l, func(_ *harness, pid int, _ syscall.Signal) error {
		switch pid {
		case 50:
			return syscall.EPERM
		case 51:
			return syscall.ESRCH
		}
		return nil
	})

	results := h.reaper.Reap("d-1", wt)

	if len(results) != 1 || results[0].PID != 52 {
		t.Fatalf("results = %+v, want only pid 52", results)
	}
	if len(h.logs) != 1 {
		t.Fatalf("logs = %q; EPERM/ESRCH must stay quiet", h.logs)
	}
}

func TestReapLogsNothingWhenNothingMatches(t *testing.T) {
	l := &fakeLister{snapshots: [][]Proc{{{PID: 60, Exe: "/usr/bin/tmux"}}}}
	h := newHarness(l, nil)

	h.reaper.Reap("d-1", wt)

	if len(h.logs) != 0 || len(h.sent) != 0 {
		t.Fatalf("logs=%q sent=%v, want none", h.logs, h.sent)
	}
}

func TestReapRefusesEmptyRelativeAndRootPaths(t *testing.T) {
	for _, path := range []string{"", "relative/dir", ".", "/"} {
		l := &fakeLister{snapshots: [][]Proc{{{PID: 70, Exe: "/anything"}, {PID: 71, Exe: "relative/dir/x"}}}}
		h := newHarness(l, nil)

		results := h.reaper.Reap("d-1", path)

		if len(results) != 0 || len(h.sent) != 0 || l.calls != 0 {
			t.Fatalf("path %q: results=%v sent=%v listed=%d, want a refusal", path, results, h.sent, l.calls)
		}
	}
}

func TestReapKillsAnIgnoredTermOnceTheDeadlinePassesHoweverSlowTheLister(t *testing.T) {
	stubborn := Proc{PID: 80, Exe: wt + "/stubborn"}
	l := &fakeLister{snapshots: [][]Proc{{stubborn}}} // ignores SIGTERM forever
	h := newHarness(l, nil)
	// Every listing costs ten times the grace, so counting Poll increments
	// would wait for a hundred polls; the wall clock must cut it short.
	l.onList = func() { h.now = h.now.Add(10 * h.reaper.Grace) }

	h.reaper.Reap("d-1", wt)

	want := []sent{{80, syscall.SIGTERM}, {80, syscall.SIGKILL}}
	if fmt.Sprint(h.sent) != fmt.Sprint(want) {
		t.Fatalf("signals = %v, want %v", h.sent, want)
	}
	if h.slept > h.reaper.Poll {
		t.Fatalf("slept %v after the deadline had already passed", h.slept)
	}
}
