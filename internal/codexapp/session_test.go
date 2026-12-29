package codexapp

import (
	"context"
	"errors"
	"testing"

	"github.com/blackpaw-studio/leo/internal/codexapp/apptest"
)

func readsThread(srv *apptest.Server, threads map[string]Thread) {
	srv.Handle("thread/read", func(c apptest.Call) {
		id := param(c, "threadId")
		c.Reply(map[string]any{"thread": threads[id]})
	})
}

func TestSessionAttachesToTheThreadInTheStatusFile(t *testing.T) {
	h := newHarness(t, withStatus(attachedStatus("a")))

	s, _ := h.attach()

	want := Current{Thread: "a", Used: true}
	if got := h.thread(); got != want {
		t.Errorf("OnThread = %+v, want %+v", got, want)
	}
	if got := s.Current(); got != want {
		t.Errorf("Current = %+v, want %+v", got, want)
	}
	if !s.Owns("a") || s.Owns("foreign") || s.Owns("") {
		t.Error("Owns must accept the current thread only")
	}
}

func TestSessionPollsForAThreadTheWrapperHasNotRecordedYet(t *testing.T) {
	h := newHarness(t, withStatus(Status{Mode: ModeAppServer}))
	s := h.run()
	h.srv.Accept()
	poll := h.clock.next(t, statusPoll)

	h.writeStatus(Status{Mode: ModeAppServer, Thread: "a"})
	poll <- timeZero

	if mode, err := s.Settled(testContext(t)); err != nil || mode != ModeAppServer {
		t.Fatalf("Settled = %q, %v", mode, err)
	}
	if got := s.Current(); got != (Current{Thread: "a"}) {
		t.Errorf("Current = %+v", got)
	}
}

func TestANewLaunchWaitsForTheWrapper(t *testing.T) {
	h := newHarness(t)
	_ = h.wrapper.Close() // the wrapper has not locked yet
	s := h.run()
	h.clock.next(t, statusPoll) <- timeZero
	poll := h.clock.next(t, statusPoll)

	lock, err := h.launch.Lock()
	if err != nil {
		t.Fatalf("the session kept the wrapper out: %v", err)
	}
	defer func() { _ = lock.Close() }()
	h.writeStatus(attachedStatus("a"))
	poll <- timeZero

	if mode, err := s.Settled(testContext(t)); err != nil || mode != ModeAppServer {
		t.Fatalf("Settled = %q, %v", mode, err)
	}
}

func TestSessionSettlesAsDirect(t *testing.T) {
	tests := []struct {
		name    string
		status  *Status
		adopted bool
		release bool
	}{
		{name: "the wrapper said so", status: &Status{Mode: ModeDirect, Reason: "codex too old"}},
		{name: "adopted with a free lock", status: &Status{Mode: ModeAppServer, Thread: "a"}, adopted: true, release: true},
		{name: "adopted with a free lock and no status", adopted: true, release: true},
		{name: "the wrapper is gone", status: &Status{Mode: ModeAppServer}, release: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.deps.Adopted = tt.adopted
			if tt.status != nil {
				h.writeStatus(*tt.status)
			}
			if tt.release {
				_ = h.wrapper.Close()
			}
			s := h.run()

			mode, err := s.Settled(testContext(t))

			if err != nil || mode != ModeDirect {
				t.Fatalf("Settled = %q, %v; want direct", mode, err)
			}
			if len(h.threads) != 0 {
				t.Errorf("reported thread %+v", <-h.threads)
			}
		})
	}
}

func TestSessionReconnectsAfterAServerDrop(t *testing.T) {
	h := newHarness(t, withStatus(attachedStatus("a")))
	s, peer := h.attach()
	h.thread()

	peer.Drop()
	second := h.srv.Accept()
	notify(second, started(thread("b")))

	if got := h.thread(); got != (Current{Thread: "b"}) {
		t.Errorf("after reconnect OnThread = %+v", got)
	}
	if !s.Owns("a") || !s.Owns("b") {
		t.Error("both threads this session followed are its own")
	}
}

func TestAThreadChangeWhileDisconnectedComesFromTheFile(t *testing.T) {
	h := newHarness(t, withStatus(attachedStatus("a")))
	h.clock = newTestClock(statusPoll, reconnectMin)
	h.deps.After = h.clock.After
	s, peer := h.attach()
	h.thread()

	peer.Drop()
	retry := h.clock.next(t, reconnectMin)
	h.writeStatus(attachedStatus("b"))
	retry <- timeZero

	if got := h.thread(); got != (Current{Thread: "b", Used: true}) {
		t.Errorf("OnThread = %+v", got)
	}
	if got := s.Current().Thread; got != "b" {
		t.Errorf("Current = %q", got)
	}
}

func TestSessionOwnsOnlyThreadsOfThisAgent(t *testing.T) {
	h := newHarness(t, withStatus(attachedStatus("a")))
	s, peer := h.attach()

	notify(peer,
		started(Thread{ID: "title", Ephemeral: true}),
		started(Thread{ID: "sub", ParentThreadID: "a"}),
		started(thread("b")))
	h.drain(peer, "c")

	for id, want := range map[string]bool{"a": true, "b": true, "c": true, "title": false, "sub": false, "x": false} {
		if got := s.Owns(id); got != want {
			t.Errorf("Owns(%q) = %v, want %v", id, got, want)
		}
	}
	// The wrapper can record a thread before the daemon hears of it.
	h.writeStatus(attachedStatus("d"))
	if !s.Owns("d") {
		t.Error("the thread in the status file is this agent's")
	}
}

func TestAnOlderActiveThreadDoesNotTakeOverAfterNew(t *testing.T) {
	// "old" was mid-turn before the daemon attached; the wrapper saw /new.
	h := newHarness(t, withStatus(Status{Mode: ModeAppServer, Thread: "new"}))
	readsThread(h.srv, map[string]Thread{"old": {ID: "old", Preview: "x", Status: ThreadStatus{Type: "active"}}})
	s, peer := h.attach()
	h.thread()

	notify(peer,
		status("old", "active", "waitingOnApproval"),
		status("old", "active"),
		status("new", "active"))

	if got := h.thread(); got != (Current{Thread: "new", Used: true}) {
		t.Errorf("OnThread = %+v, want the new thread", got)
	}
	if got := s.Current().Thread; got != "new" {
		t.Errorf("Current = %q", got)
	}
}

func TestResumingAnOldThreadTakesOver(t *testing.T) {
	old := map[string]Thread{"old": {ID: "old", Preview: "x", Status: ThreadStatus{Type: "active"}}}
	tests := []struct {
		name string
		late bool // the wrapper writes after the daemon first looks
	}{
		{name: "the wrapper already recorded it"},
		{name: "the wrapper records it a moment later", late: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, withStatus(attachedStatus("new")))
			h.clock = newTestClock(statusPoll, confirmPoll)
			h.deps.After = h.clock.After
			readsThread(h.srv, old)
			_, peer := h.attach()
			h.thread()
			if !tt.late {
				h.writeStatus(attachedStatus("old"))
			}

			notify(peer, status("old", "active"))
			if tt.late {
				poll := h.clock.next(t, confirmPoll)
				h.writeStatus(attachedStatus("old"))
				poll <- timeZero
			}

			if got := h.thread(); got != (Current{Thread: "old", Used: true}) {
				t.Errorf("OnThread = %+v", got)
			}
		})
	}
}

func TestAThreadSeenIdleThenActiveNeedsNoConfirmation(t *testing.T) {
	h := newHarness(t, withStatus(attachedStatus("new")))
	h.clock = newTestClock(statusPoll, confirmPoll)
	h.deps.After = h.clock.After
	readsThread(h.srv, map[string]Thread{"old": thread("old")})
	_, peer := h.attach()
	h.thread()

	notify(peer, status("old", "idle"), status("old", "active"))

	if got := h.thread(); got != (Current{Thread: "old", Used: true}) {
		t.Errorf("OnThread = %+v", got)
	}
}

func TestNoCallbackRunsAfterCloseReturns(t *testing.T) {
	h := newHarness(t, withStatus(attachedStatus("a")))
	entered, release := make(chan struct{}), make(chan struct{})
	var seen []string
	h.deps.OnThread = func(c Current) {
		seen = append(seen, c.Thread)
		if c.Thread == "b" {
			close(entered)
			<-release
		}
	}
	s, peer := h.attach()
	notify(peer, started(thread("b")), started(thread("c")))
	await(t, entered, "callback")

	closed := make(chan struct{})
	go func() {
		s.Close()
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("Close returned during a callback")
	case <-s.ctx.Done():
	}
	close(release)
	await(t, closed, "Close")

	if len(seen) != 2 || seen[1] != "b" {
		t.Errorf("callbacks = %v, want [a b]", seen)
	}
}

func TestSettledReportsACancelledWaitAndAClosedSession(t *testing.T) {
	h := newHarness(t)
	s := h.run()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Settled(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Settled = %v, want Canceled", err)
	}

	s.Close()

	if _, err := s.Settled(testContext(t)); !errors.Is(err, ErrSessionClosed) {
		t.Errorf("Settled = %v, want ErrSessionClosed", err)
	}
}

func TestRunAfterCloseReturnsAtOnce(t *testing.T) {
	h := newHarness(t, withStatus(attachedStatus("a")))
	s := NewSession(h.launch, h.deps)
	s.Close()
	done := make(chan struct{})
	go func() {
		s.Run(context.Background())
		close(done)
	}()
	await(t, done, "Run")
}

func TestCancellingRunsContextEndsTheSession(t *testing.T) {
	h := newHarness(t, withStatus(attachedStatus("a")))
	s := NewSession(h.launch, h.deps)
	t.Cleanup(s.Close)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.Run(ctx)
		close(done)
	}()
	h.srv.Accept()

	cancel()

	await(t, done, "Run")
}
