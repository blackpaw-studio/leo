package codexapp

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// ErrSessionClosed means the Session was closed while, or before, waiting.
var ErrSessionClosed = errors.New("codexapp: session closed")

// Deps configures a Session. Every member is optional.
//
// The callbacks never run concurrently with each other, and none runs once
// Close has returned. They may call Current, Owns, Send and Rescan, but not
// Close (it waits for them) or AwaitTurn (it waits for reads they hold up).
type Deps struct {
	// Adopted says the launch's tmux session predates this Session, so its
	// wrapper has already locked: a free lock then means it is gone or running
	// codex directly.
	Adopted bool
	// After is the clock for every wait; time.After when nil.
	After func(time.Duration) <-chan time.Time
	// OnThread reports each change of the thread on screen, including the
	// first. Persist the id only once Used: an unused thread cannot be resumed.
	OnThread func(Current)
	// OnTurns reports the recent turns of a thread each time they are read:
	// after attaching, after a send, when a turn ends and on Rescan. The same
	// turns arrive again and again.
	OnTurns func(ThreadTurns)
	// Logf receives failures the Session carries on from.
	Logf func(format string, args ...any)
}

// Session is leo's side of one launch: it waits for the wrapper, attaches to
// the app-server, follows the thread on screen and reconnects when dropped.
//
// It relies on the wrapper to write mode "app-server" to the status file once
// the server is connected and accepted, and before starting the TUI, and to
// rewrite the file on each change of the current thread.
type Session struct {
	launch Launch
	deps   Deps

	ctx    context.Context // ends on Close
	cancel context.CancelFunc
	wg     sync.WaitGroup

	busy   chan struct{} // holds a token while a callback runs
	closed atomic.Bool   // no callback starts once set

	settled    chan struct{}
	settleOnce sync.Once
	gone       chan struct{} // closed once there is no app-server

	// locked records that the wrapper has been seen to hold the launch. Only
	// Run touches it.
	locked bool

	mu      sync.Mutex
	stopped bool
	mode    Mode
	link    *link // the live connection, or nil
	last    Current
	owned   map[string]bool // threads that have been current
	sent    sentMessages
	waiters map[*waiter]bool
}

// NewSession prepares a Session; Run drives it.
func NewSession(launch Launch, deps Deps) *Session {
	if deps.After == nil {
		deps.After = time.After
	}
	if deps.Logf == nil {
		deps.Logf = func(string, ...any) {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Session{
		launch: launch, deps: deps, ctx: ctx, cancel: cancel,
		busy: make(chan struct{}, 1), settled: make(chan struct{}), gone: make(chan struct{}), owned: map[string]bool{}, waiters: map[*waiter]bool{},
	}
}

// Settled waits until it is known how to reach the agent: ModeAppServer once
// attached with a thread to send to, or ModeDirect when there is no
// app-server. A settled session stays settled while it reconnects.
func (s *Session) Settled(ctx context.Context) (Mode, error) {
	select {
	case <-s.settled:
		return s.currentMode(), nil
	default:
	}
	select {
	case <-s.settled:
		return s.currentMode(), nil
	case <-ctx.Done():
		return "", fmt.Errorf("codexapp: waiting for the app-server: %w", ctx.Err())
	case <-s.ctx.Done():
		return "", ErrSessionClosed
	}
}

// Current is the thread on screen, or the last one known while disconnected.
func (s *Session) Current() Current {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.link != nil {
		return s.link.tracker.Current()
	}
	return s.last
}

// Owns reports whether thread belongs to this agent's app-server: it has been
// on screen, or the server has announced it (subagent and ephemeral threads
// excepted), or the status file names it.
func (s *Session) Owns(thread string) bool {
	if thread == "" {
		return false
	}
	s.mu.Lock()
	owned := s.owned[thread] || (s.link != nil && s.link.tracker.knows(thread))
	s.mu.Unlock()
	if owned {
		return true
	}
	status, err := s.launch.ReadStatus()
	return err == nil && status.Thread == thread
}

// Close disconnects. It waits for a running callback, and none runs after it
// returns. It does not touch the launch: see Reap.
func (s *Session) Close() {
	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()
	s.closed.Store(true)
	s.cancel()
	s.busy <- struct{}{} // wait out a running callback
	<-s.busy
	s.wg.Wait()
}

// callback runs fn unless the Session is closed.
func (s *Session) callback(fn func()) {
	s.busy <- struct{}{}
	defer func() { <-s.busy }()
	if !s.closed.Load() {
		fn()
	}
}

func (s *Session) currentMode() Mode {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mode
}

func (s *Session) currentLink() *link {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.link
}

func (s *Session) settle() { s.settleOnce.Do(func() { close(s.settled) }) }

// publish records lk's current thread and reports it if it changed. Reading
// it inside the callback keeps reports in order.
func (s *Session) publish(lk *link) {
	s.callback(func() {
		current := lk.tracker.Current()
		s.mu.Lock()
		if s.link != lk || current.Thread == "" {
			s.mu.Unlock()
			return
		}
		changed := current != s.last
		s.last = current
		s.owned[current.Thread] = true
		s.mu.Unlock()
		s.settle()
		signal(lk.changed)
		if changed && s.deps.OnThread != nil {
			s.deps.OnThread(current)
		}
	})
}
