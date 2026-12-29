package codexapp

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/blackpaw-studio/leo/internal/codexapp/apptest"
)

func sendAsync(ctx context.Context, s *Session, id string) <-chan error {
	out := make(chan error, 1)
	go func() { out <- s.Send(ctx, id, "hello") }()
	return out
}

// silent never answers, as a stalled server would.
func silent(seen chan<- string) func(apptest.Call) {
	return func(c apptest.Call) { seen <- c.Method }
}

// loading is a resume launch: the TUI has not loaded its thread, so turn/start
// is refused until this connection's thread/resume has succeeded.
type loading struct {
	h      *harness
	s      *Session
	peer   *apptest.Peer
	resume apptest.Call // the pending thread/resume
	loaded atomic.Bool
	// received counts each turn/start before it is answered, so by the time
	// Send returns, every write it had an answer to is in it.
	received atomic.Int32
	writes   chan string // the client id of each turn/start, once answered
}

func newLoading(t *testing.T, status Status) *loading {
	t.Helper()
	l := &loading{h: newHarness(t, withStatus(status)), writes: make(chan string, 8)}
	l.h.srv.Handle("thread/resume", nil)
	l.h.srv.Handle("turn/start", func(c apptest.Call) {
		l.received.Add(1)
		if l.loaded.Load() {
			accept(c)
		} else {
			c.Fail(-32600, "thread not found")
		}
		l.writes <- param(c, "clientUserMessageId")
	})
	s, peer := l.h.attach()
	l.s, l.peer = s, peer
	if status.Used {
		l.resume = peer.Next()
	}
	return l
}

func (l *loading) load() {
	l.loaded.Store(true)
	l.resume.Reply(map[string]any{})
}

func TestSendRetriesOnceTheUsedThreadHasLoaded(t *testing.T) {
	l := newLoading(t, attachedStatus("a"))
	result := sendAsync(testContext(t), l.s, msgID)
	await(t, l.writes, "the refused write")

	l.load()

	if err := await(t, result, "Send"); err != nil {
		t.Fatalf("Send = %v", err)
	}
	if id := await(t, l.writes, "the retry"); id != msgID {
		t.Errorf("retried as %q", id)
	}
}

func TestSendGivesUpOnAThreadThatDoesNotLoad(t *testing.T) {
	tests := []struct {
		name string
		end  func(l *loading, cancel context.CancelFunc)
	}{
		{"the cap passes", func(l *loading, _ context.CancelFunc) { l.h.clock.next(l.h.t, resumeWait) <- timeZero }},
		{"the caller gives up", func(_ *loading, cancel context.CancelFunc) { cancel() }},
		{"the session closes", func(l *loading, _ context.CancelFunc) { l.s.Close() }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := newLoading(t, attachedStatus("a"))
			ctx, cancel := context.WithCancel(testContext(t))
			defer cancel()
			result := sendAsync(ctx, l.s, msgID)
			await(t, l.writes, "the refused write")
			l.h.drain(l.peer, "marker") // the refusal has reached the client

			tt.end(l, cancel)

			assertNotSent(t, await(t, result, "Send"))
			if n := l.received.Load(); n != 1 {
				t.Errorf("wrote %d times to a thread that never loaded, want once", n)
			}
		})
	}
}

func TestSendDoesNotWaitForAnUnusedThread(t *testing.T) {
	l := newLoading(t, Status{Mode: ModeAppServer, Thread: "a"})

	assertNotSent(t, await(t, sendAsync(testContext(t), l.s, msgID), "Send"))

	if n := l.received.Load(); n != 1 {
		t.Errorf("wrote %d times, want once", n)
	}
}

// 4: what a stalled server costs.
func TestSendAgainstAStalledServer(t *testing.T) {
	tests := []struct {
		name  string
		items func(seen chan<- string) func(apptest.Call)
		want  error
	}{
		{name: "the reply times out, the message is there", items: func(chan<- string) func(apptest.Call) { return items(msgID) }},
		{name: "the reply times out, the message is not", items: func(chan<- string) func(apptest.Call) { return items() }, want: ErrDeliveryUnknown},
		{name: "nothing is ever answered", items: silent, want: ErrDeliveryUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, withStatus(attachedStatus("a")))
			seen := make(chan string, 8)
			h.srv.Handle("turn/start", silent(seen))
			h.srv.Handle("thread/items/list", tt.items(seen))
			s, _ := h.attach()
			result := sendAsync(testContext(t), s, msgID)
			await(t, seen, "turn/start")

			h.clock.next(t, sendTimeout) <- timeZero
			deadline := h.clock.next(t, lookupTimeout)
			if tt.name == "nothing is ever answered" {
				await(t, seen, "the lookup")
				deadline <- timeZero
			}

			err := await(t, result, "Send")
			if !errors.Is(err, tt.want) || (tt.want == nil) != (err == nil) {
				t.Fatalf("Send = %v, want %v", err, tt.want)
			}
			if errors.Is(err, ErrNotSent) {
				t.Errorf("%v reads as safe to paste", err)
			}
		})
	}
}

func TestCloseDuringASendReportsDeliveryUnknown(t *testing.T) {
	h := newHarness(t, withStatus(attachedStatus("a")))
	seen := make(chan string, 1)
	h.srv.Handle("turn/start", silent(seen))
	s, _ := h.attach()
	result := sendAsync(testContext(t), s, msgID)
	await(t, seen, "turn/start")

	s.Close()

	err := await(t, result, "Send")
	if !errors.Is(err, ErrDeliveryUnknown) || errors.Is(err, ErrNotSent) {
		t.Errorf("Send = %v", err)
	}
}

func TestSendAndRescanFromInsideACallback(t *testing.T) {
	for _, from := range []string{"OnThread", "OnTurns"} {
		t.Run(from, func(t *testing.T) {
			h := newHarness(t, withStatus(attachedStatus("a")))
			h.srv.Handle("turn/start", accept)
			h.srv.Handle("thread/turns/list", turnsList(turn("t1", TurnCompleted)))
			sent := make(chan error, 1)
			var once atomic.Bool
			var s *Session
			send := func() {
				if once.CompareAndSwap(false, true) {
					s.Rescan()
					sent <- s.Send(testContext(t), msgID, "hello")
				}
			}
			if from == "OnThread" {
				h.deps.OnThread = func(Current) { send() }
				h.deps.OnTurns = nil
			} else {
				h.deps.OnTurns = func(ThreadTurns) { send() }
			}
			s = NewSession(h.launch, h.deps)
			t.Cleanup(s.Close)
			go s.Run(context.Background())

			if err := await(t, sent, "Send from "+from); err != nil {
				t.Errorf("Send = %v", err)
			}
		})
	}
}

// 5: "not found" needs the thread the message went to to have been searched.
func TestLocateNeedsEveryRelevantThreadSearched(t *testing.T) {
	// refusing answers items/list for every thread but bad.
	refusing := func(bad string) func(apptest.Call) {
		return func(c apptest.Call) {
			if param(c, "threadId") == bad {
				c.Fail(-32600, "no rollout found")
				return
			}
			c.Reply(itemsPage(nil))
		}
	}
	tests := []struct {
		name    string
		sendTo  bool // send "a" the message first, then move to "b"
		bad     string
		noList  bool
		unknown bool
	}{
		{name: "the thread it went to refuses", sendTo: true, bad: "a", unknown: true},
		{name: "another thread refuses", sendTo: true, bad: "b"},
		{name: "sent by an earlier session, a thread refuses", bad: "b", unknown: true},
		{name: "sent by an earlier session, all searched"},
		{name: "sent by an earlier session, threads cannot be listed", noList: true, unknown: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, withStatus(attachedStatus("a")))
			h.srv.Handle("turn/start", accept)
			h.srv.Handle("thread/items/list", refusing(tt.bad))
			h.srv.Handle("thread/loaded/list", func(c apptest.Call) {
				if tt.noList {
					c.Fail(-32601, "unknown method")
					return
				}
				c.Reply(map[string]any{"data": []string{"a", "b"}})
			})
			s, peer := h.attach()
			if tt.sendTo {
				if err := s.Send(testContext(t), msgID, "hello"); err != nil {
					t.Fatal(err)
				}
				h.drain(peer, "b")
			}

			found, err := s.Locate(testContext(t), msgID)

			if found || (err != nil) != tt.unknown {
				t.Errorf("Locate = %v, %v; want unavailable = %v", found, err, tt.unknown)
			}
		})
	}
}
