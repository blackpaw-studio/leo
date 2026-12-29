package chat

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// delivered stores an inbound message delivered by reference into assistant,
// with its pending capture, as Send leaves it.
func (f *harnessFixture) delivered(t *testing.T, text, state string) Message {
	t.Helper()
	m, err := f.svc.insert(Message{Agent: "assistant", Direction: DirectionIn, Kind: KindText, Text: text, State: state}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := Capture{MessageID: m.ID, Agent: m.Agent, Prompt: PromptPrefix + " " + text, DeliveredAt: f.clock.Now()}
	if err := f.store.AddCapture(c); err != nil {
		t.Fatal(err)
	}
	return m
}

// replies is the agent's outbound messages, oldest first, as "replyTo|text".
func (f *harnessFixture) replies(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, m := range f.thread(t, "assistant") {
		if m.Direction == DirectionOut {
			out = append(out, m.ReplyTo+"|"+m.Text)
		}
	}
	slices.Reverse(out) // the store pages newest first
	return out
}

func (f *harnessFixture) pendingCaptures(t *testing.T) []string {
	t.Helper()
	caps, err := f.store.Captures("assistant")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range caps {
		ids = append(ids, c.MessageID)
	}
	return ids
}

func chatItem(m Message) TurnItem {
	return TurnItem{Kind: TurnUserMessage, ClientID: deliveryRef(m.ID), Text: PromptPrefix + " " + m.Text}
}

func userItem(clientID, text string) TurnItem {
	return TurnItem{Kind: TurnUserMessage, ClientID: clientID, Text: text}
}

func agentItem(text string) TurnItem { return TurnItem{Kind: TurnAgentMessage, Text: text} }

var (
	turnDone = TurnItem{Kind: TurnEnded, Completed: true}
	turnCut  = TurnItem{Kind: TurnEnded} // interrupted or failed
)

func assertStrings(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") || len(got) != len(want) {
		t.Fatalf("%s = %q, want %q", what, got, want)
	}
}

func TestOnTurnsRepliesOnceToOneMessage(t *testing.T) {
	f := newFixture(t)
	m := f.delivered(t, "hello", StateDelivered)
	f.svc.OnTurns("assistant", []TurnItem{chatItem(m), agentItem("Looking."), agentItem("hi there"), turnDone}, "hi there")
	assertStrings(t, "replies", f.replies(t), m.ID+"|hi there")
	assertStrings(t, "captures", f.pendingCaptures(t))
}

func TestOnTurnsPrefersTheGivenFinalText(t *testing.T) {
	f := newFixture(t)
	m := f.delivered(t, "hello", StateDelivered)
	f.svc.OnTurns("assistant", []TurnItem{chatItem(m), agentItem("the answer"), agentItem("trailing note"), turnDone}, "the answer")
	assertStrings(t, "replies", f.replies(t), m.ID+"|the answer")
}

func TestOnTurnsSuppressedAfterChatPost(t *testing.T) {
	f := newFixture(t)
	m := f.delivered(t, "hello", StateDelivered)
	f.svc.OnTurns("assistant", []TurnItem{chatItem(m), {Kind: TurnToolCall, Tool: "leo_chat_post"}, agentItem("Posted."), turnDone}, "Posted.")
	assertStrings(t, "replies", f.replies(t))
	assertStrings(t, "captures", f.pendingCaptures(t))
}

func TestOnTurnsTwoChatMessagesInOneTurnReplyOnTheLater(t *testing.T) {
	f := newFixture(t)
	first := f.delivered(t, "one", StateDelivered)
	second := f.delivered(t, "two", StateDelivered)
	f.svc.OnTurns("assistant", []TurnItem{chatItem(first), agentItem("working"), chatItem(second), agentItem("both done"), turnDone}, "both done")
	assertStrings(t, "replies", f.replies(t), second.ID+"|both done")
	assertStrings(t, "captures", f.pendingCaptures(t))
}

func TestOnTurnsPeerMessageMidTurnDoesNotCutTheReply(t *testing.T) {
	f := newFixture(t)
	m := f.delivered(t, "hello", StateDelivered)
	f.svc.OnTurns("assistant", []TurnItem{chatItem(m), agentItem("partway"), userItem("agent-9f1c", "from a peer"), agentItem("final"), turnDone}, "final")
	assertStrings(t, "replies", f.replies(t), m.ID+"|final")
}

func TestOnTurnsPersonPromptSupersedes(t *testing.T) {
	f := newFixture(t)
	m := f.delivered(t, "hello", StateDelivered)
	f.svc.OnTurns("assistant", []TurnItem{chatItem(m), agentItem("partway"), turnCut, userItem("", "something else"), agentItem("other answer"), turnDone}, "other answer")
	assertStrings(t, "replies", f.replies(t), m.ID+"|partway")
}

// A pasted chat prompt has no capture of its own, so it owns no reply.
func TestOnTurnsPastedChatPromptDoesNotTakeTheReply(t *testing.T) {
	f := newFixture(t)
	m := f.delivered(t, "hello", StateDelivered)
	f.svc.OnTurns("assistant", []TurnItem{chatItem(m), userItem("", "[Leo Chat] pasted"), agentItem("final"), turnDone}, "final")
	assertStrings(t, "replies", f.replies(t), m.ID+"|final")
}

// Turns read together settle as their own Stops would have.
func TestOnTurnsCompletedTurnKeepsItsReplyWhenReadLater(t *testing.T) {
	f := newFixture(t)
	first := f.delivered(t, "one", StateDelivered)
	second := f.delivered(t, "two", StateDelivered)
	f.svc.OnTurns("assistant", []TurnItem{
		chatItem(first), agentItem("answer one"), turnDone,
		chatItem(second), agentItem("answer two"), turnDone,
		userItem("agent-9f1c", "from a peer"), agentItem("thanks, peer"), turnDone,
	}, "thanks, peer")
	assertStrings(t, "replies", f.replies(t), first.ID+"|answer one", second.ID+"|answer two")
}

func TestOnTurnsDeliveredTwicePostsOnce(t *testing.T) {
	f := newFixture(t)
	m := f.delivered(t, "hello", StateDelivered)
	items := []TurnItem{chatItem(m), agentItem("hi"), turnDone}
	f.svc.OnTurns("assistant", items, "hi")
	f.svc.OnTurns("assistant", items, "hi")
	assertStrings(t, "replies", f.replies(t), m.ID+"|hi")
}

func TestOnTurnsMatchesByRefNotText(t *testing.T) {
	f := newFixture(t)
	first := f.delivered(t, "ok", StateDelivered)
	second := f.delivered(t, "ok", StateDelivered)
	f.svc.OnTurns("assistant", []TurnItem{userItem("", "[Leo Chat] ok"), agentItem("typed"), turnDone, chatItem(second), agentItem("for the second"), turnDone}, "for the second")
	assertStrings(t, "replies", f.replies(t), second.ID+"|for the second")
	assertStrings(t, "captures", f.pendingCaptures(t), first.ID)
}

func TestOnTurnsMarksAFailedMessageDelivered(t *testing.T) {
	f := newFixture(t)
	m := f.delivered(t, "hello", StateFailed)
	f.svc.OnTurns("assistant", []TurnItem{chatItem(m), agentItem("hi"), turnDone}, "hi")
	got, _ := f.store.Message(m.ID)
	if got.State != StateDelivered {
		t.Fatalf("state = %s", got.State)
	}
	if u := f.pub.waitUpdate(t); u.Message.ID != m.ID || u.Message.State != StateDelivered {
		t.Fatalf("update = %+v", u.Message)
	}
}

func TestOnTurnsKeepsUnmatchedCapturesForADay(t *testing.T) {
	f := newFixture(t)
	m := f.delivered(t, "hello", StateDelivered)
	other := []TurnItem{userItem("", "typed"), agentItem("sure"), turnDone}
	f.clock.Advance(24*time.Hour - time.Minute)
	f.svc.OnTurns("assistant", other, "sure")
	assertStrings(t, "captures", f.pendingCaptures(t), m.ID)
	f.clock.Advance(time.Minute)
	f.svc.OnTurns("assistant", other, "sure")
	assertStrings(t, "captures", f.pendingCaptures(t))
	assertStrings(t, "replies", f.replies(t))
}

// An old capture whose turn comes after another completed one still posts.
func TestOnTurnsDoesNotExpireACaptureFoundInALaterTurn(t *testing.T) {
	f := newFixture(t)
	m := f.delivered(t, "hello", StateDelivered)
	f.clock.Advance(48 * time.Hour)
	f.svc.OnTurns("assistant", []TurnItem{userItem("", "typed"), agentItem("sure"), turnDone, chatItem(m), agentItem("late"), turnDone}, "late")
	assertStrings(t, "replies", f.replies(t), m.ID+"|late")
}

func TestOnTurnsAfterCloseLeavesCapturesPending(t *testing.T) {
	f := newFixture(t)
	m := f.delivered(t, "hello", StateDelivered)
	f.svc.Close()
	f.svc.OnTurns("assistant", []TurnItem{chatItem(m), agentItem("hi"), turnDone}, "hi")
	assertStrings(t, "captures", f.pendingCaptures(t), m.ID)
	if !f.logs.has("assistant", "captures left pending") {
		t.Fatal("not logged")
	}
}

// A prompt steered into the running turn folds in, whoever sent it.
func TestOnTurnsSteeredPromptFoldsIntoTheTurn(t *testing.T) {
	for name, steer := range map[string]TurnItem{
		"typed": userItem("", "also Y"),
		"web":   userItem("web-1", "also Y"),
		"task":  userItem("task-1", "also Y"),
		"peer":  userItem("agent-1", "also Y"),
	} {
		for said, before := range map[string][]TurnItem{"silent": nil, "after text": {agentItem("Looking")}} {
			t.Run(name+" "+said, func(t *testing.T) {
				f := newFixture(t)
				m := f.delivered(t, "hello", StateDelivered)
				items := append([]TurnItem{chatItem(m)}, before...)
				f.svc.OnTurns("assistant", append(items, steer, agentItem("final"), turnDone), "final")
				assertStrings(t, "replies", f.replies(t), m.ID+"|final")
			})
		}
	}
}

func TestOnTurnsPeerOpenedTurnSupersedesAnInterruptedOne(t *testing.T) {
	f := newFixture(t)
	m := f.delivered(t, "hello", StateDelivered)
	f.svc.OnTurns("assistant", []TurnItem{
		chatItem(m), agentItem("partway"), turnCut,
		userItem("agent-9f1c", "from a peer"), agentItem("peer answer"), turnDone,
	}, "peer answer")
	assertStrings(t, "replies", f.replies(t), m.ID+"|partway")
}

func TestOnTurnsChatPostInAnInterruptedTurnDoesNotSuppressTheNext(t *testing.T) {
	f := newFixture(t)
	first := f.delivered(t, "one", StateDelivered)
	second := f.delivered(t, "two", StateDelivered)
	f.svc.OnTurns("assistant", []TurnItem{
		chatItem(first), {Kind: TurnToolCall, Tool: "leo_chat_post"}, turnCut,
		chatItem(second), agentItem("answer two"), turnDone,
	}, "answer two")
	assertStrings(t, "replies", f.replies(t), second.ID+"|answer two")
}

func TestOnTurnsCutTurnWaitsForACompletedOne(t *testing.T) {
	f := newFixture(t)
	m := f.delivered(t, "hello", StateDelivered)
	f.svc.OnTurns("assistant", []TurnItem{chatItem(m), agentItem("partway"), turnCut}, "")
	assertStrings(t, "captures", f.pendingCaptures(t), m.ID)
	assertStrings(t, "replies", f.replies(t))
}

// As at a claude Stop: the next chat message owns the reply.
func TestOnTurnsCutChatTurnFollowedByAChatTurnRepliesToTheLater(t *testing.T) {
	f := newFixture(t)
	first := f.delivered(t, "one", StateDelivered)
	second := f.delivered(t, "two", StateDelivered)
	f.svc.OnTurns("assistant", []TurnItem{chatItem(first), agentItem("partway"), turnCut, chatItem(second), agentItem("answer two"), turnDone}, "answer two")
	assertStrings(t, "replies", f.replies(t), second.ID+"|answer two")
	assertStrings(t, "captures", f.pendingCaptures(t))
}

func TestOnTurnsConcurrentReadsPostOnce(t *testing.T) {
	f := newFixture(t)
	m := f.delivered(t, "hello", StateDelivered)
	items := []TurnItem{chatItem(m), agentItem("hi"), turnDone}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { f.svc.OnTurns("assistant", items, "hi") })
	}
	wg.Wait()
	assertStrings(t, "replies", f.replies(t), m.ID+"|hi")
}
