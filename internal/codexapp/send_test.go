package codexapp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/blackpaw-studio/leo/internal/codexapp/apptest"
)

const msgID = "chat-7"

func accept(c apptest.Call) { c.Reply(map[string]any{"turn": map[string]any{"id": "t1"}}) }
func drop(c apptest.Call)   { c.Drop() }

// itemsPage answers thread/items/list with one user message per client id.
func itemsPage(next any, clientIDs ...string) map[string]any {
	data := []any{map[string]any{"turnId": "t1", "item": map[string]any{"type": "reasoning", "content": []string{"hm"}}}}
	for _, id := range clientIDs {
		data = append(data, map[string]any{"turnId": "t1", "item": map[string]any{"type": "userMessage", "clientId": id}})
	}
	return map[string]any{"data": data, "nextCursor": next}
}

func items(clientIDs ...string) func(apptest.Call) {
	return func(c apptest.Call) { c.Reply(itemsPage(nil, clientIDs...)) }
}

func TestSendOutcomes(t *testing.T) {
	var lookups atomic.Int32
	tests := []struct {
		name    string
		start   func(apptest.Call)
		items   func(apptest.Call)
		loaded  []string
		want    error // nil means delivered
		looksUp bool
		writes  int // turn/start calls, 1 unless set
	}{
		{name: "accepted", start: accept},
		{
			name:  "an error reply",
			start: func(c apptest.Call) { c.Fail(-32600, "thread not loaded") },
			want:  ErrNotSent, writes: 2, // the thread is used: tried once more
		},
		{
			name:  "dropped after the write, message there",
			start: drop, items: items("other", msgID), looksUp: true,
		},
		{
			name:  "dropped after the write, message absent",
			start: drop, items: items("other"), looksUp: true, want: ErrDeliveryUnknown,
		},
		{
			name:  "dropped, message recorded just after the first look",
			start: drop,
			items: func() func(apptest.Call) {
				var n atomic.Int32
				return func(c apptest.Call) {
					if n.Add(1) == 1 {
						c.Reply(itemsPage(nil))
						return
					}
					c.Reply(itemsPage(nil, msgID))
				}
			}(),
			looksUp: true,
		},
		{
			name:  "dropped, message on an older page",
			start: drop,
			items: func(c apptest.Call) {
				if param(c, "cursor") == "" {
					c.Reply(itemsPage("page-2", "newer"))
					return
				}
				c.Reply(itemsPage(nil, msgID))
			},
			looksUp: true,
		},
		{
			name:  "dropped, message in another loaded thread",
			start: drop,
			items: func(c apptest.Call) {
				if param(c, "threadId") == "b" {
					c.Reply(itemsPage(nil, msgID))
					return
				}
				c.Reply(itemsPage(nil))
			},
			loaded: []string{"a", "b"}, looksUp: true,
		},
		{
			name:    "dropped and the lookup fails",
			start:   drop,
			items:   func(c apptest.Call) { c.Fail(-32603, "boom") },
			looksUp: true, want: ErrDeliveryUnknown,
		},
		{
			name:    "dropped and every lookup connection drops",
			start:   drop,
			items:   drop,
			looksUp: true, want: ErrDeliveryUnknown,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lookups.Store(0)
			h := newHarness(t, withStatus(attachedStatus("a")))
			sent := make(chan json.RawMessage, 4)
			h.srv.Handle("turn/start", func(c apptest.Call) {
				sent <- c.Params
				tt.start(c)
			})
			h.srv.Handle("thread/items/list", func(c apptest.Call) {
				lookups.Add(1)
				if tt.items == nil {
					c.Reply(itemsPage(nil))
					return
				}
				tt.items(c)
			})
			h.srv.Handle("thread/loaded/list", func(c apptest.Call) { c.Reply(map[string]any{"data": tt.loaded}) })
			s, _ := h.attach()

			err := s.Send(testContext(t), msgID, "hello")

			if !errors.Is(err, tt.want) || (tt.want == nil) != (err == nil) {
				t.Fatalf("Send = %v, want %v", err, tt.want)
			}
			if tt.want == ErrDeliveryUnknown && errors.Is(err, ErrNotSent) {
				t.Fatalf("%v reads as safe to paste", err)
			}
			if want := max(1, tt.writes); len(sent) != want {
				t.Fatalf("turn/start written %d times, want %d", len(sent), want)
			}
			params := string(<-sent)
			for _, want := range []string{`"threadId":"a"`, `"clientUserMessageId":"` + msgID + `"`, `"text":"hello"`} {
				if !strings.Contains(params, want) {
					t.Errorf("turn/start %s lacks %s", params, want)
				}
			}
			if got := lookups.Load() > 0; got != tt.looksUp {
				t.Errorf("looked up = %v, want %v", got, tt.looksUp)
			}
		})
	}
}

// mustNotWrite fails the test if the server is asked to start a turn.
func mustNotWrite(h *harness) {
	h.srv.Handle("turn/start", func(c apptest.Call) {
		h.t.Error("turn/start was written")
		accept(c)
	})
}

func assertNotSent(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrNotSent) || errors.Is(err, ErrDeliveryUnknown) {
		t.Errorf("Send = %v, want ErrNotSent", err)
	}
}

func TestSendWritesNothing(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	t.Run("direct mode", func(t *testing.T) {
		h := newHarness(t, withStatus(Status{Mode: ModeDirect, Reason: "old codex"}))
		mustNotWrite(h)
		assertNotSent(t, h.run().Send(testContext(t), msgID, "hello"))
	})
	t.Run("no thread yet", func(t *testing.T) {
		h := newHarness(t, withStatus(Status{Mode: ModeAppServer}))
		mustNotWrite(h)
		s := h.run()
		h.srv.Accept()
		h.clock.next(t, statusPoll)
		assertNotSent(t, s.Send(cancelled, msgID, "hello"))
	})
	t.Run("connecting fails", func(t *testing.T) {
		launch := newTestLaunch(t, apptest.SocketDir(t))
		lock, err := launch.Lock()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lock.Close() }()
		if err := launch.WriteStatus(attachedStatus("a")); err != nil {
			t.Fatal(err)
		}
		clock := newTestClock(reconnectMin)
		s := NewSession(launch, Deps{After: clock.After})
		t.Cleanup(s.Close)
		go s.Run(context.Background())
		clock.next(t, reconnectMin) // the first dial has failed
		assertNotSent(t, s.Send(cancelled, msgID, "hello"))
	})
	t.Run("between connections", func(t *testing.T) {
		h := newHarness(t, withStatus(attachedStatus("a")))
		h.clock = newTestClock(statusPoll, reconnectMin)
		h.deps.After = h.clock.After
		mustNotWrite(h)
		s, peer := h.attach()
		peer.Drop()
		h.clock.next(t, reconnectMin)
		assertNotSent(t, s.Send(testContext(t), msgID, "hello"))
	})
	t.Run("caller already cancelled", func(t *testing.T) {
		h := newHarness(t, withStatus(attachedStatus("a")))
		mustNotWrite(h)
		s, _ := h.attach()
		assertNotSent(t, s.Send(cancelled, msgID, "hello"))
	})
	t.Run("no message id", func(t *testing.T) {
		h := newHarness(t, withStatus(attachedStatus("a")))
		mustNotWrite(h)
		s, _ := h.attach()
		assertNotSent(t, s.Send(testContext(t), "", "hello"))
	})
	t.Run("closed session", func(t *testing.T) {
		h := newHarness(t, withStatus(attachedStatus("a")))
		mustNotWrite(h)
		s, _ := h.attach()
		s.Close()
		assertNotSent(t, s.Send(testContext(t), msgID, "hello"))
	})
}

func TestSendIgnoresCancellationOnceWriting(t *testing.T) {
	h := newHarness(t, withStatus(attachedStatus("a")))
	s, peer := h.attach()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Send(ctx, msgID, "hello") }()
	call := peer.Next() // turn/start: the write has happened
	cancel()

	call.Reply(map[string]any{"turn": map[string]any{"id": "t1"}})

	if err := await(t, done, "Send"); err != nil {
		t.Errorf("Send = %v", err)
	}
}

func TestLocate(t *testing.T) {
	t.Run("in the current thread", func(t *testing.T) {
		h := newHarness(t, withStatus(attachedStatus("a")))
		h.srv.Handle("thread/items/list", items(msgID))
		found, err := h.run().Locate(testContext(t), msgID)
		if err != nil || !found {
			t.Errorf("Locate = %v, %v", found, err)
		}
	})
	t.Run("nowhere", func(t *testing.T) {
		h := newHarness(t, withStatus(attachedStatus("a")))
		h.srv.Handle("thread/items/list", items("other"))
		found, err := h.run().Locate(testContext(t), msgID)
		if err != nil || found {
			t.Errorf("Locate = %v, %v", found, err)
		}
	})
	t.Run("no app-server", func(t *testing.T) {
		h := newHarness(t, withStatus(Status{Mode: ModeDirect}))
		found, err := h.run().Locate(testContext(t), msgID)
		if err == nil || found {
			t.Errorf("Locate = %v, %v; want unavailable", found, err)
		}
	})
	t.Run("search refused", func(t *testing.T) {
		h := newHarness(t, withStatus(attachedStatus("a")))
		h.srv.Handle("thread/items/list", func(c apptest.Call) { c.Fail(-32601, "unknown method") })
		found, err := h.run().Locate(testContext(t), msgID)
		if err == nil || found {
			t.Errorf("Locate = %v, %v; want unavailable", found, err)
		}
	})
}
