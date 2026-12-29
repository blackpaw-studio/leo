package chat

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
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

// fakeLocator is a conversation that can be asked once attached is closed (nil
// is attached already).
type fakeLocator struct {
	attached chan struct{}
	readyErr error
	found    bool
	err      error
	waiting  chan struct{} // closed when Ready is called

	mu    sync.Mutex
	asked string
	// readyBounded and locateBounded report whether each had a deadline.
	readyBounded, locateBounded bool
}

func (l *fakeLocator) Ready(ctx context.Context) error {
	l.mu.Lock()
	_, l.readyBounded = ctx.Deadline()
	l.mu.Unlock()
	if l.waiting != nil {
		close(l.waiting)
	}
	if l.attached != nil {
		select {
		case <-l.attached:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return l.readyErr
}

func (l *fakeLocator) Locate(ctx context.Context, ref string) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.asked = ref
	_, l.locateBounded = ctx.Deadline()
	return l.found, l.err
}

func TestRecoverAsksTheConversationWhetherAPendingMessageArrived(t *testing.T) {
	cases := []struct {
		name    string
		locator *fakeLocator
		state   string
		asked   bool
		note    string
	}{
		{"found", &fakeLocator{found: true}, StateDelivered, true, ""},
		{"not found", &fakeLocator{}, StateFailed, true, "may have arrived"},
		{"lookup failed", &fakeLocator{err: errors.New("rpc timeout")}, StateFailed, true, "may have arrived"},
		{"never attaches", &fakeLocator{readyErr: errors.New("agent stopped")}, StateFailed, false, "may have arrived"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			m := f.pendingByRef(t)
			f.locator = tc.locator
			if err := f.svc.Recover(); err != nil {
				t.Fatal(err)
			}
			f.svc.Flush()
			got, _ := f.store.Message(m.ID)
			want := ""
			if tc.asked {
				want = deliveryRef(m.ID)
			}
			if got.State != tc.state || tc.locator.asked != want {
				t.Fatalf("state = %s, asked %q", got.State, tc.locator.asked)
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

// The time allowed for a lookup starts once the conversation can be asked.
func TestRecoverBoundsTheLookupNotTheWaitToAttach(t *testing.T) {
	f := newFixture(t)
	f.pendingByRef(t)
	l := &fakeLocator{found: true}
	f.locator = l
	if err := f.svc.Recover(); err != nil {
		t.Fatal(err)
	}
	f.svc.Flush()
	if l.readyBounded || !l.locateBounded {
		t.Fatalf("ready bounded %v, lookup bounded %v", l.readyBounded, l.locateBounded)
	}
}

func TestRecoverLookupBlocksNeitherRecoverNorANewSend(t *testing.T) {
	f := newFixture(t)
	old := f.pendingByRef(t)
	l := &fakeLocator{found: true, attached: make(chan struct{}), waiting: make(chan struct{})}
	f.locator = l
	if err := f.svc.Recover(); err != nil {
		t.Fatal(err)
	}
	<-l.waiting
	m, err := f.svc.Send(context.Background(), "assistant", SendRequest{Text: "new"})
	if err != nil {
		t.Fatal(err)
	}
	if u := f.pub.waitUpdate(t); u.Message.ID != m.ID || u.Message.State != StateDelivered {
		t.Fatalf("update = %+v", u.Message)
	}
	close(l.attached)
	f.svc.Flush()
	if got, _ := f.store.Message(old.ID); got.State != StateDelivered {
		t.Fatalf("state = %s", got.State)
	}
}

// A shutdown leaves the question to the next daemon.
func TestCloseWhileWaitingToAskLeavesTheMessagePending(t *testing.T) {
	f := newFixture(t)
	m := f.pendingByRef(t)
	l := &fakeLocator{attached: make(chan struct{}), waiting: make(chan struct{})}
	f.locator = l
	if err := f.svc.Recover(); err != nil {
		t.Fatal(err)
	}
	<-l.waiting
	f.svc.Close()
	got, _ := f.store.Message(m.ID)
	if got.State != StatePending {
		t.Fatalf("state = %s", got.State)
	}
	assertStrings(t, "notes", f.notes(t))
}
