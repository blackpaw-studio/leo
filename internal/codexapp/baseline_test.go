package codexapp

import (
	"context"
	"encoding/json"
	"testing"
)

// loadedServer answers thread/loaded/list and thread/read.
type loadedServer struct {
	threads readsFrom
	pages   [][]string // loaded ids, a page per element
	refuse  map[string]bool
}

func (s loadedServer) Call(ctx context.Context, method string, params, out any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	var req struct {
		ThreadID string `json:"threadId"`
		Cursor   string `json:"cursor"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return err
	}
	if s.refuse[method] || s.refuse[req.ThreadID] {
		return &RPCError{Method: method, Message: "refused"}
	}
	if method != "thread/loaded/list" {
		return s.threads.Call(ctx, method, params, out)
	}
	page := 0
	if req.Cursor != "" {
		page = 1
	}
	res := map[string]any{"data": []string{}}
	if page < len(s.pages) {
		res["data"] = s.pages[page]
	}
	if page+1 < len(s.pages) {
		res["nextCursor"] = "next"
	}
	reply, err := json.Marshal(res)
	if err != nil {
		return err
	}
	return json.Unmarshal(reply, out)
}

func activeThread(id string) Thread {
	return Thread{ID: id, Preview: "x", Status: ThreadStatus{Type: "active"}}
}

func TestBaselineKeepsLoadedThreadsFromTakingOver(t *testing.T) {
	threads := readsFrom{"a": activeThread("a"), "b": thread("b"), "idle": thread("idle"), "late": activeThread("late")}
	pages := [][]string{{"b"}, {"a", "idle"}}
	onB := Current{Thread: "b"}

	tests := []struct {
		name    string
		refuse  map[string]bool
		events  []event
		want    Current
		failure bool
	}{
		{name: "an active thread on a later page changing flags", events: []event{status("a", "active", "waitingOnApproval")}, want: onB},
		{name: "a thread idle at the baseline turning active", events: []event{status("idle", "active")}, want: Current{Thread: "idle", Used: true}},
		{name: "a new thread", events: []event{started(thread("c"))}, want: Current{Thread: "c"}},
		{name: "a thread loaded since", events: []event{status("late", "active")}, want: Current{Thread: "late", Used: true}},
		{
			name: "the list fails: an unknown thread does not take over", failure: true,
			refuse: map[string]bool{"thread/loaded/list": true},
			events: []event{status("a", "active", "waitingOnApproval"), status("a", "active")}, want: onB,
		},
		{
			name: "one read fails: that thread does not take over", failure: true,
			refuse: map[string]bool{"a": true},
			events: []event{status("idle", "active")}, want: Current{Thread: "idle", Used: true},
		},
		{
			name: "the list fails: idle then active still takes over", failure: true,
			refuse: map[string]bool{"thread/loaded/list": true},
			events: []event{status("a", "idle"), status("a", "active")}, want: Current{Thread: "a", Used: true},
		},
		{
			name: "the list fails: a new thread still takes over", failure: true,
			refuse: map[string]bool{"thread/loaded/list": true},
			events: []event{started(thread("c"))}, want: Current{Thread: "c"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := NewTracker(loadedServer{threads: threads, pages: pages, refuse: tt.refuse}, onB, nil)

			err := tr.Baseline(context.Background())

			if (err != nil) != tt.failure {
				t.Fatalf("Baseline = %v", err)
			}
			if got := tr.Current(); got != onB {
				t.Fatalf("Baseline moved to %+v", got)
			}
			for _, e := range tt.events {
				// A read refused above is refused here too.
				if err := apply(t, tr, e); err != nil && !tt.failure {
					t.Fatal(err)
				}
			}
			if got := tr.Current(); got != tt.want {
				t.Errorf("Current() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestBaselineReportsThatTheCurrentThreadIsNowUsed(t *testing.T) {
	var changes []Current
	server := loadedServer{threads: readsFrom{"b": activeThread("b")}, pages: [][]string{{"b"}}}
	tr := NewTracker(server, Current{Thread: "b"}, func(c Current) { changes = append(changes, c) })

	if err := tr.Baseline(context.Background()); err != nil {
		t.Fatal(err)
	}

	if len(changes) != 1 || changes[0] != (Current{Thread: "b", Used: true}) {
		t.Errorf("changes = %+v", changes)
	}
}
