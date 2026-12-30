package codexapp

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/blackpaw-studio/leo/internal/codexapp/apptest"
)

func prompt(clientID, text string) map[string]any {
	return map[string]any{"type": "userMessage", "clientId": clientID,
		"content": []any{map[string]any{"type": "text", "text": text}}}
}

func answer(text, phase string) map[string]any {
	return map[string]any{"type": "agentMessage", "text": text, "phase": phase}
}

func turn(id string, status TurnStatus, items ...map[string]any) map[string]any {
	return map[string]any{"id": id, "status": status, "items": items}
}

// turnsList answers thread/turns/list, newest first as codex does.
func turnsList(turns ...map[string]any) func(apptest.Call) {
	return func(c apptest.Call) { c.Reply(map[string]any{"data": turns}) }
}

func completed(thread string) event {
	return event{"turn/completed", map[string]any{"threadId": thread}}
}

func (h *harness) nextTurns() ThreadTurns {
	h.t.Helper()
	return await(h.t, h.turns, "turns")
}

func TestTurnsAreReadOldestFirstOnAttach(t *testing.T) {
	h := newHarness(t, withStatus(attachedStatus("a")))
	h.srv.Handle("thread/turns/list", turnsList(
		turn("t2", TurnInProgress, prompt("chat-2", "two")),
		turn("t1", TurnCompleted,
			map[string]any{"type": "reasoning", "content": []string{"thinking"}},
			prompt("chat-1", "one"),
			map[string]any{"type": "mcpToolCall", "server": "leo", "tool": "leo_chat_post", "status": "completed"},
			answer("done", "final_answer")),
	))
	h.attach()

	got := h.nextTurns()

	if got.Thread != "a" || len(got.Turns) != 2 || got.Turns[0].ID != "t1" {
		t.Fatalf("turns = %+v", got)
	}
	items := got.Turns[0].Items
	if items[1].UserText() != "one" || items[1].ClientID != "chat-1" {
		t.Errorf("prompt = %+v", items[1])
	}
	if items[2].Type != ItemMCPToolCall || items[2].Server != "leo" || items[2].Tool != "leo_chat_post" {
		t.Errorf("tool call = %+v", items[2])
	}
}

func TestResumeIsRetriedUntilTheRolloutExists(t *testing.T) {
	h := newHarness(t, withStatus(Status{Mode: ModeAppServer, Thread: "a"}))
	var resumes atomic.Int32
	h.srv.Handle("thread/resume", func(c apptest.Call) {
		if resumes.Add(1) < 3 {
			c.Fail(-32600, "no rollout found for thread id a")
			return
		}
		// Nothing else: a setting here would undo what the user changed in
		// the TUI once the thread had been unloaded.
		if string(c.Params) != `{"excludeTurns":true,"threadId":"a"}` {
			t.Errorf("resume %s", c.Params)
		}
		c.Reply(map[string]any{})
	})
	h.srv.Handle("thread/turns/list", turnsList(turn("t1", TurnCompleted, answer("hi", "final_answer"))))
	_, peer := h.attach()

	notify(peer, status("a", "active")) // a typed first message

	if got := h.nextTurns(); got.Turns[0].FinalText() != "hi" {
		t.Errorf("turns = %+v", got)
	}
	if resumes.Load() != 3 {
		t.Errorf("resumed %d times, want 3", resumes.Load())
	}
}

func TestSubscribingGivesUpAndTriesAgainLater(t *testing.T) {
	h := newHarness(t, withStatus(attachedStatus("a")))
	h.clock = newTestClock(statusPoll)
	h.deps.After = h.clock.After
	var resumes atomic.Int32
	failed := make(chan struct{}, 4)
	h.deps.Logf = func(format string, _ ...any) {
		if strings.HasPrefix(format, "codexapp: subscribe") {
			failed <- struct{}{}
		}
	}
	h.srv.Handle("thread/resume", func(c apptest.Call) {
		if resumes.Add(1) <= subscribeAttempts {
			c.Fail(-32600, "no rollout found")
			return
		}
		c.Reply(map[string]any{})
	})
	h.srv.Handle("thread/turns/list", turnsList(turn("t1", TurnCompleted)))
	s, _ := h.attach()
	await(t, failed, "the subscription to give up")

	s.Rescan()

	h.nextTurns()
}

func TestATurnThatEndedBeforeTheSubscriptionIsReported(t *testing.T) {
	// A never-used thread: the send is the first reason to subscribe to it.
	h := newHarness(t, withStatus(Status{Mode: ModeAppServer, Thread: "a"}))
	h.srv.Handle("turn/start", accept)
	h.srv.Handle("thread/turns/list", turnsList(turn("t1", TurnCompleted, prompt(msgID, "hello"))))
	s, _ := h.attach()

	if err := s.Send(testContext(t), msgID, "hello"); err != nil {
		t.Fatal(err)
	}

	// No turn/completed is ever pushed.
	if got := h.nextTurns(); got.Turns[0].ID != "t1" {
		t.Errorf("turns = %+v", got)
	}
}

func TestConcurrentTriggersNeverRunTwoReadsAtOnce(t *testing.T) {
	h := newHarness(t, withStatus(attachedStatus("a")))
	h.srv.Handle("thread/turns/list", nil) // the test answers each read
	s, peer := h.attach()
	first := peer.Next()
	// marker proves the notifications before it were handled, and that the
	// client wrote nothing else first.
	marker := func(id string) {
		t.Helper()
		notify(peer, status(id, "active"))
		call := peer.Next()
		if call.Method != "thread/read" {
			t.Fatalf("client sent %s %s, want only thread/read", call.Method, call.Params)
		}
		call.Reply(map[string]any{"thread": Thread{ID: id, Ephemeral: true}})
	}

	notify(peer, completed("a"), completed("a"), status("a", "idle"))
	s.Rescan()
	marker("m1")
	first.Reply(map[string]any{"data": []any{turn("t1", TurnCompleted)}})

	second := peer.Next()
	if second.Method != "thread/turns/list" {
		t.Fatalf("client sent %s, want the coalesced read", second.Method)
	}
	second.Reply(map[string]any{"data": []any{turn("t2", TurnCompleted)}})
	h.nextTurns()
	h.nextTurns()
	marker("m2")
}

func TestForeignThreadsAreNotRead(t *testing.T) {
	h := newHarness(t, withStatus(attachedStatus("a")))
	var others atomic.Int32
	h.srv.Handle("thread/turns/list", func(c apptest.Call) {
		if param(c, "threadId") != "a" {
			others.Add(1)
		}
		turnsList(turn("t1", TurnCompleted))(c)
	})
	_, peer := h.attach()
	h.nextTurns()

	notify(peer, started(Thread{ID: "sub", ParentThreadID: "a"}), status("sub", "idle"), status("x", "idle"), completed("a"))
	h.nextTurns()

	if others.Load() != 0 {
		t.Errorf("read %d foreign threads", others.Load())
	}
}

func TestTurnsAreReadAgainAfterAReconnect(t *testing.T) {
	h := newHarness(t, withStatus(attachedStatus("a")))
	h.srv.Handle("thread/turns/list", turnsList(turn("t1", TurnCompleted)))
	_, peer := h.attach()
	h.nextTurns()

	peer.Drop()

	h.nextTurns()
}

type awaited struct {
	turn   Turn
	opened bool
	err    error
}

func awaitTurnAsync(ctx context.Context, s *Session, id string) <-chan awaited {
	out := make(chan awaited, 1)
	go func() {
		turn, opened, err := s.AwaitTurn(ctx, id)
		out <- awaited{turn, opened, err}
	}()
	return out
}

func TestAwaitTurnReturnsAtOnceForATurnTheMessageOpened(t *testing.T) {
	h := newHarness(t, withStatus(attachedStatus("a")))
	h.srv.Handle("thread/turns/list", turnsList(turn("t1", TurnInProgress, prompt(msgID, "go"))))
	s, _ := h.attach()

	got := await(t, awaitTurnAsync(testContext(t), s, msgID), "AwaitTurn")

	if got.err != nil || !got.opened || got.turn.ID != "t1" {
		t.Errorf("AwaitTurn = %+v", got)
	}
}

func TestAwaitTurnWaitsOutASteeredTurnInTheThreadItWentTo(t *testing.T) {
	h := newHarness(t, withStatus(attachedStatus("a")))
	h.srv.Handle("turn/start", accept)
	var done atomic.Bool
	read := make(chan struct{}, 64)
	h.srv.Handle("thread/turns/list", func(c apptest.Call) {
		if param(c, "threadId") != "a" {
			turnsList()(c)
			return
		}
		status := TurnInProgress
		if done.Load() {
			status = TurnCompleted
		}
		turnsList(turn("t1", status, prompt("chat-1", "first"), prompt(msgID, "also"),
			answer("thinking", "commentary"), answer("pineapple", "final_answer")))(c)
		read <- struct{}{}
	})
	s, peer := h.attach()
	await(t, read, "the attach read")
	if err := s.Send(testContext(t), msgID, "also"); err != nil {
		t.Fatal(err)
	}
	h.drain(peer, "b") // /new: the message's turn is still in "a"
	result := awaitTurnAsync(testContext(t), s, msgID)
	select {
	case <-read:
	case got := <-result:
		t.Fatalf("returned while the turn ran: %+v", got)
	}

	done.Store(true)
	notify(peer, completed("a"))

	got := await(t, result, "AwaitTurn")
	if got.err != nil || got.opened || got.turn.FinalText() != "pineapple" {
		t.Errorf("AwaitTurn = %+v", got)
	}
}

func TestAwaitTurnFailures(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	t.Run("the wait times out", func(t *testing.T) {
		h := newHarness(t, withStatus(attachedStatus("a")))
		s, _ := h.attach()
		got := await(t, awaitTurnAsync(cancelled, s, msgID), "AwaitTurn")
		if !errors.Is(got.err, context.Canceled) || got.opened {
			t.Errorf("AwaitTurn = %+v", got)
		}
	})
	t.Run("the session closes", func(t *testing.T) {
		h := newHarness(t, withStatus(attachedStatus("a")))
		s, _ := h.attach()
		result := awaitTurnAsync(testContext(t), s, msgID)
		s.Close()
		if got := await(t, result, "AwaitTurn"); !errors.Is(got.err, ErrSessionClosed) {
			t.Errorf("AwaitTurn = %+v", got)
		}
	})
	t.Run("no app-server", func(t *testing.T) {
		h := newHarness(t, withStatus(Status{Mode: ModeDirect}))
		got := await(t, awaitTurnAsync(testContext(t), h.run(), msgID), "AwaitTurn")
		if got.err == nil {
			t.Errorf("AwaitTurn = %+v", got)
		}
	})
}

func TestFinalText(t *testing.T) {
	say := func(text, phase string) Item { return Item{Type: ItemAgentMessage, Text: text, Phase: phase} }
	tests := []struct {
		name  string
		items []Item
		want  string
	}{
		{"the final answer, not later commentary", []Item{say("answer", PhaseFinalAnswer), say("aside", "commentary")}, "answer"},
		{"the last of several final answers", []Item{say("one", PhaseFinalAnswer), say("two", PhaseFinalAnswer)}, "two"},
		{"otherwise the last assistant message", []Item{say("first", ""), say("last", ""), {Type: "reasoning"}}, "last"},
		{"nothing said", []Item{{Type: ItemUserMessage}}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := (Turn{Items: tt.items}).FinalText(); got != tt.want {
				t.Errorf("FinalText = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAwaitTurnEndsWhenTheWrapperGoesAway(t *testing.T) {
	for name, reaped := range map[string]bool{"leaving its files": false, "and it is reaped": true} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, withStatus(attachedStatus("a")))
			read := make(chan struct{}, 8)
			h.srv.Handle("thread/turns/list", func(c apptest.Call) {
				turnsList()(c)
				read <- struct{}{}
			})
			s, peer := h.attach()
			await(t, read, "the attach read")
			result := awaitTurnAsync(testContext(t), s, msgID)
			await(t, read, "AwaitTurn's read")

			_ = h.wrapper.Close()
			if reaped {
				if err := h.launch.unlink(); err != nil {
					t.Fatal(err)
				}
			}
			peer.Drop()

			if got := await(t, result, "AwaitTurn"); got.err == nil {
				t.Errorf("AwaitTurn = %+v", got)
			}
			if mode, err := s.Settled(testContext(t)); err != nil || mode != ModeDirect {
				t.Errorf("Settled = %q, %v; want direct", mode, err)
			}
			assertNotSent(t, s.Send(testContext(t), msgID, "hello"))
		})
	}
}

// 1: codex can accept a message before turns/list shows it.
func TestAwaitTurnReadsAgainUntilTheMessageShows(t *testing.T) {
	h := newHarness(t, withStatus(attachedStatus("a")))
	var shown atomic.Bool
	read := make(chan struct{}, 64)
	h.srv.Handle("thread/turns/list", func(c apptest.Call) {
		if shown.Load() {
			turnsList(turn("t1", TurnInProgress, prompt(msgID, "go")))(c)
		} else {
			turnsList(turn("t1", TurnInProgress))(c)
		}
		read <- struct{}{}
	})
	s, _ := h.attach()
	await(t, read, "the attach read")
	result := awaitTurnAsync(testContext(t), s, msgID)
	await(t, read, "AwaitTurn's read")
	h.clock.next(t, turnRereadMin) <- timeZero
	await(t, read, "the first re-read")

	shown.Store(true)

	// No notification arrives: only the clock can bring the next read.
	got := await(t, result, "AwaitTurn")
	if got.err != nil || !got.opened || got.turn.ID != "t1" {
		t.Errorf("AwaitTurn = %+v", got)
	}
}
