package codexapp

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
)

const (
	methodThreadStarted = "thread/started"
	methodThreadStatus  = "thread/status/changed"
	methodThreadRead    = "thread/read"
)

// Caller is the part of *Conn a Tracker needs.
type Caller interface {
	Call(ctx context.Context, method string, params, out any) error
}

// Tracker feeds a connection's notifications to a Follower. Give it every
// notification, from Conn.OnNotify or a handler of your own:
//
//	tracker := codexapp.NewTracker(conn, seed, onChange)
//	conn.OnNotify(func(method string, raw json.RawMessage) {
//		if err := tracker.Handle(ctx, method, raw); err != nil { … }
//	})
//
// Because Conn holds notifications until OnNotify, a caller can connect, read
// the seed from the status file and then register: the backlog is replayed.
type Tracker struct {
	caller   Caller
	onChange func(Current)

	mu       sync.Mutex
	follower Follower
}

// NewTracker follows threads from seed. onChange, which may be nil, runs from
// Handle each time the current thread or its Used flag changes.
func NewTracker(caller Caller, seed Current, onChange func(Current)) *Tracker {
	return &Tracker{caller: caller, onChange: onChange, follower: NewFollower(seed)}
}

// Current is the thread on screen. It is safe to call from any goroutine.
func (t *Tracker) Current() Current {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.follower.Current()
}

// Handle applies one notification; other methods are ignored. Calls must not
// overlap, since order matters: a Conn's handler guarantees that.
//
// An error leaves the state as it was. A thread that could not be read is
// classified again the next time it turns active.
func (t *Tracker) Handle(ctx context.Context, method string, raw json.RawMessage) error {
	switch method {
	case methodThreadStarted:
		var p struct {
			Thread Thread `json:"thread"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return fmt.Errorf("codexapp: %s: %w", method, err)
		}
		t.update(func(f Follower) Follower { return f.Started(p.Thread) })
	case methodThreadStatus:
		return t.statusChanged(ctx, raw)
	}
	return nil
}

func (t *Tracker) statusChanged(ctx context.Context, raw json.RawMessage) error {
	var p struct {
		ThreadID string       `json:"threadId"`
		Status   ThreadStatus `json:"status"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return fmt.Errorf("codexapp: %s: %w", methodThreadStatus, err)
	}
	unknown := false
	t.update(func(f Follower) Follower {
		next, isUnknown := f.StatusChanged(p.ThreadID, p.Status)
		unknown = isUnknown
		return next
	})
	if !unknown {
		return nil
	}
	var res struct {
		Thread Thread `json:"thread"`
	}
	if err := t.caller.Call(ctx, methodThreadRead, map[string]any{"threadId": p.ThreadID}, &res); err != nil {
		return fmt.Errorf("codexapp: classify thread %s: %w", p.ThreadID, err)
	}
	t.update(func(f Follower) Follower { return f.Classified(res.Thread) })
	return nil
}

// update applies change and reports a new Current, outside the lock.
func (t *Tracker) update(change func(Follower) Follower) {
	t.mu.Lock()
	before := t.follower.Current()
	t.follower = change(t.follower)
	after := t.follower.Current()
	t.mu.Unlock()
	if after != before && t.onChange != nil {
		t.onChange(after)
	}
}
