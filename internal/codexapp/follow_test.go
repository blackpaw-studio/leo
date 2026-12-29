package codexapp

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/blackpaw-studio/leo/internal/codexapp/apptest"
)

type event struct {
	method string
	params any
}

func started(t Thread) event {
	return event{"thread/started", map[string]any{"thread": t}}
}

func status(id, kind string, flags ...string) event {
	return event{"thread/status/changed", map[string]any{
		"threadId": id,
		"status":   ThreadStatus{Type: kind, ActiveFlags: flags},
	}}
}

func thread(id string) Thread { return Thread{ID: id, Status: ThreadStatus{Type: "idle"}} }

// readsFrom answers thread/read from a fixed set of threads.
type readsFrom map[string]Thread

func (r readsFrom) Call(_ context.Context, method string, params, out any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	var req struct {
		ThreadID string `json:"threadId"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return err
	}
	found, ok := r[req.ThreadID]
	if method != "thread/read" || !ok {
		return &RPCError{Method: method, Message: "thread not loaded: " + req.ThreadID}
	}
	reply, err := json.Marshal(map[string]any{"thread": found})
	if err != nil {
		return err
	}
	return json.Unmarshal(reply, out)
}

func apply(t *testing.T, tr *Tracker, e event) error {
	t.Helper()
	raw, err := json.Marshal(e.params)
	if err != nil {
		t.Fatal(err)
	}
	return tr.Handle(context.Background(), e.method, raw)
}

func TestTrackerFollowsTheThreadOnScreen(t *testing.T) {
	ephemeral := Thread{ID: "title", Ephemeral: true, Status: ThreadStatus{Type: "idle"}}
	subagent := Thread{ID: "sub", ParentThreadID: "a", Status: ThreadStatus{Type: "idle"}}
	resumed := Thread{ID: "old", Preview: "earlier work", Status: ThreadStatus{Type: "idle"}}

	tests := []struct {
		name   string
		seed   Current
		reads  readsFrom
		events []event
		want   []Current // every change reported, in order
	}{
		{
			name:   "the first thread, used once it has a turn",
			events: []event{started(thread("a")), status("a", "active"), status("a", "idle")},
			want:   []Current{{Thread: "a"}, {Thread: "a", Used: true}},
		},
		{
			name:   "a thread started with history is already used",
			events: []event{started(resumed)},
			want:   []Current{{Thread: "old", Used: true}},
		},
		{
			name:   "/new",
			events: []event{started(thread("a")), status("a", "active"), status("a", "idle"), started(thread("b"))},
			want:   []Current{{Thread: "a"}, {Thread: "a", Used: true}, {Thread: "b"}},
		},
		{
			name:   "an ephemeral thread",
			events: []event{started(thread("a")), started(ephemeral), status("title", "active")},
			want:   []Current{{Thread: "a"}},
		},
		{
			name:   "a subagent thread",
			events: []event{started(thread("a")), started(subagent), status("sub", "active")},
			want:   []Current{{Thread: "a"}},
		},
		{
			name:   "an unknown thread turning active",
			seed:   Current{Thread: "a", Used: true},
			reads:  readsFrom{"old": resumed},
			events: []event{status("old", "active")},
			want:   []Current{{Thread: "old", Used: true}},
		},
		{
			name: "an unknown subagent turning active",
			seed: Current{Thread: "a", Used: true},
			reads: readsFrom{
				"sub": {ID: "sub", ParentThreadID: "a", Status: ThreadStatus{Type: "active"}},
			},
			events: []event{status("sub", "active"), status("sub", "idle"), status("sub", "active")},
		},
		{
			name:   "an unknown thread going idle is not on screen",
			seed:   Current{Thread: "a", Used: true},
			events: []event{status("old", "idle"), status("old", "notLoaded")},
		},
		{
			name: "an already-active older thread changing flags after /new does not take over",
			events: []event{
				started(thread("a")), status("a", "active"),
				started(thread("b")),
				status("a", "active", "waitingOnApproval"), status("a", "active"),
			},
			want: []Current{{Thread: "a"}, {Thread: "a", Used: true}, {Thread: "b"}},
		},
		{
			name: "/resume of a known thread",
			events: []event{
				started(thread("a")), status("a", "active"), status("a", "idle"),
				started(thread("b")), status("a", "active"),
			},
			want: []Current{{Thread: "a"}, {Thread: "a", Used: true}, {Thread: "b"}, {Thread: "a", Used: true}},
		},
		{
			name:   "replaying the seeded thread's start keeps it used",
			seed:   Current{Thread: "a", Used: true},
			events: []event{started(thread("a"))},
		},
		{
			name:   "other notifications",
			seed:   Current{Thread: "a"},
			events: []event{{"turn/completed", map[string]any{"threadId": "b"}}, {"something/new", nil}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var changes []Current
			tr := NewTracker(tt.reads, tt.seed, func(c Current) { changes = append(changes, c) })
			for _, e := range tt.events {
				if err := apply(t, tr, e); err != nil {
					t.Fatalf("%s: %v", e.method, err)
				}
			}
			if !slices.Equal(changes, tt.want) {
				t.Errorf("changes = %+v, want %+v", changes, tt.want)
			}
			last := tt.seed
			if len(tt.want) > 0 {
				last = tt.want[len(tt.want)-1]
			}
			if got := tr.Current(); got != last {
				t.Errorf("Current() = %+v, want %+v", got, last)
			}
		})
	}
}

func TestTrackerRetriesClassifyingAfterAFailedRead(t *testing.T) {
	reads := readsFrom{}
	tr := NewTracker(reads, Current{Thread: "a"}, nil)

	err := apply(t, tr, status("b", "active"))
	var rpc *RPCError
	if !errors.As(err, &rpc) {
		t.Fatalf("err = %v, want the read's RPCError", err)
	}
	if got := tr.Current().Thread; got != "a" {
		t.Fatalf("followed an unclassified thread: %q", got)
	}

	reads["b"] = thread("b")
	if err := apply(t, tr, status("b", "active")); err != nil {
		t.Fatal(err)
	}
	if got := tr.Current(); got != (Current{Thread: "b", Used: true}) {
		t.Errorf("Current() = %+v", got)
	}
}

func TestTrackerReportsBadParams(t *testing.T) {
	tr := NewTracker(readsFrom{}, Current{}, nil)
	for _, method := range []string{"thread/started", "thread/status/changed"} {
		if err := tr.Handle(context.Background(), method, json.RawMessage(`[]`)); err == nil {
			t.Errorf("%s: no error for bad params", method)
		}
	}
}

func TestFollowerIsImmutable(t *testing.T) {
	before := NewFollower(Current{Thread: "a"})
	after := before.Started(thread("b"))
	unchanged, _ := after.StatusChanged("b", ThreadStatus{Type: "active"})

	if got := before.Current(); got != (Current{Thread: "a"}) {
		t.Errorf("before = %+v", got)
	}
	if got := after.Current(); got != (Current{Thread: "b"}) {
		t.Errorf("after = %+v", got)
	}
	if got := unchanged.Current(); got != (Current{Thread: "b", Used: true}) {
		t.Errorf("next = %+v", got)
	}
}

func TestBufferedReplayEndsOnTheNewestThread(t *testing.T) {
	srv := apptest.New(t)
	srv.Handle("thread/read", func(c apptest.Call) { c.Reply(map[string]any{"thread": thread("a")}) })
	conn, peer := dialFake(t, srv)
	// Pushed before anyone listens, as during the daemon's read of the status
	// file.
	for _, e := range []event{status("a", "active"), started(thread("b")), started(thread("c"))} {
		peer.Notify(e.method, e.params)
	}
	peer.Notify("test/end", nil)

	tr := NewTracker(conn, Current{Thread: "c", Used: true}, nil)
	ctx := testContext(t)
	done := make(chan error, 8)
	conn.OnNotify(func(method string, raw json.RawMessage) {
		if err := tr.Handle(ctx, method, raw); err != nil || method == "test/end" {
			done <- err
		}
	})

	if err := await(t, done, "replay"); err != nil {
		t.Fatal(err)
	}
	if got := tr.Current(); got != (Current{Thread: "c", Used: true}) {
		t.Errorf("Current() = %+v", got)
	}
}
