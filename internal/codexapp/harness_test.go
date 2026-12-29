package codexapp

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/codexapp/apptest"
)

// testClock fires every timer at once, except the deadlines and the durations
// a test holds to fire itself.
type testClock struct {
	mu   sync.Mutex
	held map[time.Duration]chan chan time.Time
}

func newTestClock(held ...time.Duration) *testClock {
	c := &testClock{held: map[time.Duration]chan chan time.Time{}}
	for _, d := range append(held, sendTimeout, resumeWait, lookupTimeout, turnRereadMin) {
		c.held[d] = make(chan chan time.Time, 256)
	}
	return c
}

func (c *testClock) After(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if held, ok := c.held[d]; ok {
		held <- ch
		return ch
	}
	ch <- time.Time{}
	return ch
}

// next waits for the session to start a held timer and returns its trigger.
func (c *testClock) next(t *testing.T, d time.Duration) chan time.Time {
	t.Helper()
	c.mu.Lock()
	held := c.held[d]
	c.mu.Unlock()
	return await(t, held, "a "+d.String()+" timer")
}

// harness is a launch with a held lock (the wrapper), a fake server on its
// socket, and a session.
type harness struct {
	t       *testing.T
	launch  Launch
	srv     *apptest.Server
	wrapper *Lock
	clock   *testClock
	threads chan Current
	turns   chan ThreadTurns
	deps    Deps
	session *Session
}

type harnessOption func(*harness)

func withStatus(s Status) harnessOption {
	return func(h *harness) { h.writeStatus(s) }
}

func attachedStatus(thread string) Status {
	return Status{Mode: ModeAppServer, Thread: thread, Used: true}
}

// newHarness builds everything but does not run the session. The server
// answers resume, turns/list and loaded/list with nothing.
func newHarness(t *testing.T, opts ...harnessOption) *harness {
	t.Helper()
	launch := newTestLaunch(t, apptest.SocketDir(t))
	lock, err := launch.Lock()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	h := &harness{
		t: t, launch: launch, wrapper: lock, clock: newTestClock(statusPoll),
		threads: make(chan Current, 64), turns: make(chan ThreadTurns, 64),
	}
	h.srv = apptest.Listen(t, launch.Socket())
	h.srv.Handle("thread/resume", func(c apptest.Call) { c.Reply(map[string]any{}) })
	h.srv.Handle("thread/turns/list", func(c apptest.Call) { c.Reply(map[string]any{"data": []any{}}) })
	h.srv.Handle("thread/loaded/list", func(c apptest.Call) { c.Reply(map[string]any{"data": []any{}}) })
	h.deps = Deps{
		After:    h.clock.After,
		OnThread: func(c Current) { h.threads <- c },
		OnTurns:  func(tt ThreadTurns) { h.turns <- tt },
		Logf:     t.Logf,
	}
	for _, opt := range opts {
		opt(h)
	}
	return h
}

func (h *harness) writeStatus(s Status) {
	h.t.Helper()
	if err := h.launch.WriteStatus(s); err != nil {
		h.t.Fatal(err)
	}
}

// run starts the session.
func (h *harness) run() *Session {
	h.t.Helper()
	h.session = NewSession(h.launch, h.deps)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.session.Run(context.Background())
	}()
	h.t.Cleanup(func() {
		h.session.Close()
		await(h.t, done, "Run to return")
	})
	return h.session
}

// attach runs the session and waits for its first connection to settle.
func (h *harness) attach() (*Session, *apptest.Peer) {
	h.t.Helper()
	s := h.run()
	peer := h.srv.Accept()
	if mode, err := s.Settled(testContext(h.t)); err != nil || mode != ModeAppServer {
		h.t.Fatalf("Settled = %q, %v", mode, err)
	}
	return s, peer
}

func (h *harness) thread() Current {
	h.t.Helper()
	return await(h.t, h.threads, "a thread change")
}

func notify(peer *apptest.Peer, events ...event) {
	for _, e := range events {
		peer.Notify(e.method, e.params)
	}
}

// drain returns once the session has handled everything pushed before it, by
// pushing a thread start and waiting for it to be reported.
func (h *harness) drain(peer *apptest.Peer, marker string) {
	h.t.Helper()
	notify(peer, started(thread(marker)))
	for h.thread().Thread != marker {
	}
}

var timeZero time.Time

// param reads one string member of a call's params.
func param(c apptest.Call, name string) string {
	var p map[string]any
	_ = json.Unmarshal(c.Params, &p)
	s, _ := p[name].(string)
	return s
}
