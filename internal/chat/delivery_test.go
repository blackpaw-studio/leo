package chat

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// notes is the agent's system notes.
func (f *harnessFixture) notes(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, m := range f.thread(t, "assistant") {
		if m.Kind == KindSystem {
			out = append(out, m.Text)
		}
	}
	return out
}

func (f *harnessFixture) sendAndSettle(t *testing.T, text string) Message {
	t.Helper()
	m, err := f.svc.Send(context.Background(), "assistant", SendRequest{Text: text})
	if err != nil {
		t.Fatal(err)
	}
	f.svc.Flush()
	stored, err := f.store.Message(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

func TestSendUnknownDeliveryKeepsTheCaptureAndSaysSo(t *testing.T) {
	f := newFixture(t)
	f.deliver.err = fmt.Errorf("turn/start: %w", ErrDeliveryUnknown)
	f.deliver.capturedOnErr = true
	m := f.sendAndSettle(t, "hi")
	if m.State != StateFailed {
		t.Fatalf("state = %s", m.State)
	}
	assertStrings(t, "captures", f.pendingCaptures(t), m.ID)
	if notes := f.notes(t); len(notes) != 1 || !strings.Contains(notes[0], "may have arrived") {
		t.Fatalf("notes = %q", notes)
	}
}

// The turn showed up before the send gave up: nothing is unconfirmed.
func TestSendUnknownDeliveryAlreadySeenInATurnStaysDelivered(t *testing.T) {
	f := newFixture(t)
	f.deliver.err = ErrDeliveryUnknown
	f.deliver.capturedOnErr = true
	f.deliver.onDeliver = func() {
		f.svc.OnTurns("assistant", []TurnItem{userItem(f.deliver.refs[0], "[Leo Chat] hi"), agentItem("hello"), turnDone}, "hello")
	}
	m := f.sendAndSettle(t, "hi")
	if m.State != StateDelivered {
		t.Fatalf("state = %s", m.State)
	}
	assertStrings(t, "notes", f.notes(t))
	assertStrings(t, "replies", f.replies(t), m.ID+"|hello")
}

func TestSendWithoutCaptureRemovesIt(t *testing.T) {
	f := newFixture(t)
	f.deliver.harness = "codex" // pasted: the fake reports no capture
	m := f.sendAndSettle(t, "hi")
	if m.State != StateDelivered {
		t.Fatalf("state = %s", m.State)
	}
	assertStrings(t, "captures", f.pendingCaptures(t))
}

func TestSendFailureRemovesTheCaptureEvenWhenCaptured(t *testing.T) {
	f := newFixture(t)
	f.deliver.err = errors.New("no such thread")
	f.deliver.capturedOnErr = true
	f.sendAndSettle(t, "hi")
	assertStrings(t, "captures", f.pendingCaptures(t))
}

func TestCloseMidSendLeavesACapturedMessagePendingWithItsCapture(t *testing.T) {
	for name, err := range map[string]error{"cancelled": context.Canceled, "unknown": ErrDeliveryUnknown} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			started := make(chan struct{})
			f.svc.opts.Deliver = blockingDeliverer{started: started, captured: true, err: err}
			m, sendErr := f.svc.Send(context.Background(), "assistant", SendRequest{Text: "slow"})
			if sendErr != nil {
				t.Fatal(sendErr)
			}
			<-started
			f.svc.Close()
			got, _ := f.store.Message(m.ID)
			if got.State != StatePending {
				t.Fatalf("state = %s", got.State)
			}
			assertStrings(t, "captures", f.pendingCaptures(t), m.ID)
			assertStrings(t, "notes", f.notes(t))
		})
	}
}

// pendingByRef stores a message the last daemon left mid-delivery.
func (f *harnessFixture) pendingByRef(t *testing.T) Message {
	t.Helper()
	m := f.delivered(t, "hi", StatePending)
	if err := f.store.SetDeliveryRef(m.ID, deliveryRef(m.ID)); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestRecoverAsksTheConversationWhetherAPendingMessageArrived(t *testing.T) {
	cases := []struct {
		name  string
		found bool
		err   error
		state string
		note  string
	}{
		{"found", true, nil, StateDelivered, ""},
		{"not found", false, nil, StateFailed, "may have arrived"},
		{"unavailable", false, errors.New("no app-server"), StateFailed, "may have arrived"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			m := f.pendingByRef(t)
			var asked string
			f.locate = func(_ context.Context, ref string) (bool, error) {
				asked = ref
				return tc.found, tc.err
			}
			if err := f.svc.Recover(); err != nil {
				t.Fatal(err)
			}
			f.svc.Flush()
			got, _ := f.store.Message(m.ID)
			if got.State != tc.state || asked != deliveryRef(m.ID) {
				t.Fatalf("state = %s, asked %q", got.State, asked)
			}
			assertStrings(t, "captures", f.pendingCaptures(t), m.ID)
			notes := f.notes(t)
			if tc.note == "" {
				assertStrings(t, "notes", notes)
			} else if len(notes) != 1 || !strings.Contains(notes[0], tc.note) {
				t.Fatalf("notes = %q", notes)
			}
		})
	}
}

// The lookup waits for a session to attach, so Recover must not wait for it,
// and a shutdown leaves the question to the next daemon.
func TestRecoverDoesNotWaitForTheLookupAndCloseLeavesItPending(t *testing.T) {
	f := newFixture(t)
	m := f.pendingByRef(t)
	started := make(chan struct{})
	f.locate = func(ctx context.Context, _ string) (bool, error) {
		close(started)
		<-ctx.Done()
		return false, ctx.Err()
	}
	if err := f.svc.Recover(); err != nil {
		t.Fatal(err)
	}
	<-started
	f.svc.Close()
	got, _ := f.store.Message(m.ID)
	if got.State != StatePending {
		t.Fatalf("state = %s", got.State)
	}
	assertStrings(t, "notes", f.notes(t))
}
