package push

import (
	"bytes"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/chat"
	"github.com/blackpaw-studio/leo/internal/observe"
)

// toggle is a presence hold the test flips.
type toggle struct{ on bool }

func (t *toggle) held() bool { return t.on }

func TestPresenceHoldDropsNeedsInputAndSendsAgainAfterward(t *testing.T) {
	hold := &toggle{on: true}
	n := idleNotifier(WithPresenceHold(hold.held))
	n.Publish(activity("a", observe.AttentionNeedsInput, nil))
	noAlert(t, n)

	// The held alert is dropped, never queued for later: the same state does
	// not re-fire when presence ends, only the next transition sends.
	hold.on = false
	noAlert(t, n)
	n.Publish(activity("a", observe.AttentionWorking, nil))
	n.Publish(activity("a", observe.AttentionNeedsInput, nil))
	if a := nextQueued(t, n); a.Kind != string(observe.AttentionNeedsInput) {
		t.Fatalf("alert = %+v", a)
	}
}

func TestPresenceHoldDropsChatMessages(t *testing.T) {
	hold := &toggle{on: true}
	n := idleNotifier(WithPresenceHold(hold.held))
	msg := chat.Message{ID: "m1", Agent: "a", Direction: chat.DirectionOut, Kind: chat.KindText, Text: "hi"}
	n.Publish(chatEvent(msg))
	noAlert(t, n)

	hold.on = false
	msg.ID = "m2"
	n.Publish(chatEvent(msg))
	if a := nextQueued(t, n); a.MessageID != "m2" {
		t.Fatalf("alert = %+v", a)
	}
}

// A permission alert waiting for its chat message can be released after the
// Mac claimed presence; it must still be dropped.
func TestPresenceHoldDropsAReleasedHeldPermissionAlert(t *testing.T) {
	hold := &toggle{}
	timers := &fakeAfter{}
	n := idleNotifier(WithPermissionWait(2*time.Second), WithPresenceHold(hold.held))
	n.afterFunc = timers.afterFunc

	n.Publish(activity("a", observe.AttentionNeedsInput, permissionReason))
	noAlert(t, n) // waiting for the chat message
	hold.on = true
	n.Publish(chatEvent(chat.Message{ID: "p1", Agent: "a", Direction: chat.DirectionOut, Kind: chat.KindPermission, State: chat.StateOpen}))
	noAlert(t, n)

	// The timer path too: settle the prompt so the next alert has to wait.
	hold.on = false
	n.Publish(chatUpdate(chat.Message{ID: "p1", Agent: "a", Direction: chat.DirectionOut, Kind: chat.KindPermission, State: chat.StateAnswered}))
	n.Publish(activity("a", observe.AttentionWorking, nil))
	n.Publish(activity("a", observe.AttentionNeedsInput, permissionReason))
	hold.on = true
	timers.fire()
	noAlert(t, n)
}

// State tracking continues while held, so a questions card seen during
// presence still stands in for the agent's needs_input afterward.
func TestPresenceHoldKeepsTrackingState(t *testing.T) {
	hold := &toggle{on: true}
	timers := &fakeAfter{}
	n := idleNotifier(WithPermissionWait(2*time.Second), WithPresenceHold(hold.held))
	n.afterFunc = timers.afterFunc

	n.Publish(chatEvent(questionsCard("c1", chat.StateOpen)))
	hold.on = false
	n.Publish(activity("a", observe.AttentionNeedsInput, questionReason))
	timers.fire()
	noAlert(t, n)
}

func TestPresenceHoldLogsEachDroppedAlert(t *testing.T) {
	var buf bytes.Buffer
	hold := &toggle{on: true}
	n := idleNotifier(WithPresenceHold(hold.held), WithNotifierLogger(log.New(&buf, "", 0)))
	n.Publish(activity("agent-x", observe.AttentionNeedsInput, nil))
	n.Publish(chatEvent(chat.Message{ID: "m1", Agent: "agent-y", Direction: chat.DirectionOut, Kind: chat.KindText, Text: "hi"}))
	got := buf.String()
	for _, want := range []string{"push held: presence live (agent-x, needs_input)", "push held: presence live (agent-y, chat)"} {
		if !strings.Contains(got, want) {
			t.Errorf("log %q missing %q", got, want)
		}
	}
}
