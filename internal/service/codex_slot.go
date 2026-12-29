package service

import (
	"context"
	"errors"
	"sync"

	"github.com/blackpaw-studio/leo/internal/agent"
	"github.com/blackpaw-studio/leo/internal/codexapp"
)

var (
	errCodexDirect  = errors.New("the agent runs codex without an app-server")
	errCodexStopped = agent.ErrAgentNotRunning
)

// codexRun is leo's side of one launch behind an app-server.
type codexRun struct {
	launch  codexapp.Launch
	session *codexapp.Session
	// used is closed once a thread that has had a turn is on screen.
	used chan struct{}
	// tookTurn is closed once a turn that started after the launch is seen.
	tookTurn chan struct{}
	// check compares codex's permissions with what was asked for, closing
	// checked when done; nil when there is nothing to check.
	check   func(context.Context)
	checked chan struct{}

	ctx    context.Context // ends when the launch does
	cancel context.CancelFunc
	wg     sync.WaitGroup
	// starting orders start against close, which a stop can reach first.
	starting sync.Mutex
}

// goWait runs fn until the launch ends; close waits for it.
func (r *codexRun) goWait(fn func(context.Context)) {
	r.wg.Go(func() { fn(r.ctx) })
}

// mode is how the launch runs codex, from the session once it has settled and
// from the wrapper's status until then; "" while unknown.
func (r *codexRun) mode() codexapp.Mode {
	now, cancel := context.WithCancel(context.Background())
	cancel()
	if mode, err := r.session.Settled(now); err == nil {
		return mode
	}
	status, err := r.launch.ReadStatus()
	if err != nil {
		return ""
	}
	return status.Mode
}

// close disconnects from the launch and leaves it running. No session callback
// runs once it has returned.
func (r *codexRun) close() {
	r.starting.Lock()
	r.cancel()
	r.starting.Unlock()
	r.session.Close()
	r.wg.Wait()
}

// codexSlot holds the current app-server launch of one agent, across restarts
// and renames. It exists before the agent is visible, so a sender that is
// early waits instead of missing it.
type codexSlot struct {
	mu      sync.Mutex
	changed chan struct{} // closed and replaced on every change
	run     *codexRun     // nil between launches
	left    *codexRun     // the last run, disconnected but not reaped
	err     error         // why no run is coming; errCodexStopped is final

	reaping sync.Mutex // held while a launch is being reaped
}

func newCodexSlot() *codexSlot { return &codexSlot{changed: make(chan struct{})} }

// put installs the next launch, or the reason there is none. It reports false,
// changing nothing, once the agent has stopped.
func (s *codexSlot) put(run *codexRun, err error) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if errors.Is(s.err, errCodexStopped) {
		return false
	}
	s.run, s.err = run, err
	s.announceLocked()
	return true
}

// take removes the run for the caller to reap, including one already left.
// next is why no other is coming; nil means one may be.
func (s *codexSlot) take(next error) *codexRun {
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.run
	if run == nil {
		run = s.left
	}
	s.run, s.left = nil, nil
	if !errors.Is(s.err, errCodexStopped) {
		s.err = next
	}
	s.announceLocked()
	return run
}

// leave stops senders for good and returns the run for the caller to
// disconnect. A stop can still take it.
func (s *codexSlot) leave() *codexRun {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run != nil {
		s.run, s.left = nil, s.run
	}
	s.err = errCodexStopped
	s.announceLocked()
	return s.left
}

func (s *codexSlot) announceLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *codexSlot) current() *codexRun {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.run
}

// await waits for a launch to talk to. It fails with errCodexDirect or
// errCodexStopped when none is coming, or with ctx's error.
func (s *codexSlot) await(ctx context.Context) (*codexRun, error) {
	for {
		s.mu.Lock()
		run, err, changed := s.run, s.err, s.changed
		s.mu.Unlock()
		if run != nil || err != nil {
			return run, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		}
	}
}
