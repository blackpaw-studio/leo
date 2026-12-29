package codexapp

import (
	"encoding/json"
	"errors"
	"slices"
	"time"
)

const (
	// thread/resume fails until the thread's first turn exists: retry it for
	// up to 30 s.
	subscribeRetry    = 200 * time.Millisecond
	subscribeAttempts = 150
	turnsPerRead      = 20

	methodTurnCompleted = "turn/completed"
)

// Rescan reads the turns of the thread on screen and of every thread a message
// went to, reporting them to OnTurns. Use it when a consumer of OnTurns
// becomes ready. It does nothing while disconnected: attaching rescans.
func (s *Session) Rescan() {
	if lk := s.currentLink(); lk != nil {
		s.rescan(lk)
	}
}

func (s *Session) rescan(lk *link) {
	current := lk.tracker.Current()
	s.mu.Lock()
	var threads []string
	if current.Used {
		threads = append(threads, current.Thread)
	}
	for _, m := range s.sent {
		threads = append(threads, m.thread)
	}
	for w := range s.waiters {
		threads = append(threads, w.thread)
	}
	s.mu.Unlock()
	slices.Sort(threads)
	for _, thread := range slices.Compact(threads) {
		s.want(lk, thread)
	}
}

// want asks for thread's turns: now if subscribed, else once subscribed.
func (s *Session) want(lk *link, thread string) {
	if lk.isSubscribed(thread) {
		lk.markDirty(thread)
		return
	}
	s.subscribe(lk, thread)
}

// subscribe resumes thread so that codex reports its turns to this
// connection, then has it read: a turn may have ended already.
func (s *Session) subscribe(lk *link, thread string) {
	lk.spawnSubscription(thread,
		func() error { return s.resume(lk, thread) },
		func(err error) { s.deps.Logf("codexapp: subscribe to %s: %v", thread, err) })
}

// resume calls thread/resume, retrying while codex refuses.
func (s *Session) resume(lk *link, thread string) (err error) {
	params := map[string]any{"threadId": thread, "excludeTurns": true}
	for range subscribeAttempts {
		err = lk.conn.Call(lk.ctx, "thread/resume", params, nil)
		var refused *RPCError
		if !errors.As(err, &refused) {
			return err
		}
		select {
		case <-lk.ctx.Done():
			return lk.ctx.Err()
		case <-s.deps.After(subscribeRetry):
		}
	}
	return err
}

// watch turns notifications into reads.
func (s *Session) watch(lk *link, method string, raw json.RawMessage) {
	if method != methodTurnCompleted && method != methodThreadStatus {
		return
	}
	var p struct {
		ThreadID string       `json:"threadId"`
		Status   ThreadStatus `json:"status"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		s.deps.Logf("codexapp: %s: %v", method, err)
		return
	}
	switch {
	case method == methodTurnCompleted, p.Status.Type == "idle":
		if s.ours(lk, p.ThreadID) {
			lk.markDirty(p.ThreadID)
		}
	case p.Status.Type == statusActive && p.ThreadID == lk.tracker.Current().Thread:
		s.subscribe(lk, p.ThreadID) // a message typed in the TUI
	}
}

// ours reports whether thread's turns are worth reading.
func (s *Session) ours(lk *link, thread string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.owned[thread] || lk.tracker.knows(thread)
}

// readLoop is the only reader of turns, so reads never overlap; triggers that
// arrive during one coalesce into the next.
func (s *Session) readLoop(lk *link) {
	for {
		select {
		case <-lk.ctx.Done():
			return
		case <-lk.conn.Done():
			return
		case <-lk.wake:
		}
		for thread, ok := lk.nextDirty(); ok && lk.ctx.Err() == nil; thread, ok = lk.nextDirty() {
			s.read(lk, thread)
		}
	}
}

func (s *Session) read(lk *link, thread string) {
	var res struct {
		Data []Turn `json:"data"`
	}
	err := lk.conn.Call(lk.ctx, "thread/turns/list", map[string]any{
		"threadId": thread, "itemsView": "full", "limit": turnsPerRead, "sortDirection": "desc",
	}, &res)
	if err != nil {
		if lk.ctx.Err() == nil {
			s.deps.Logf("codexapp: read turns of %s: %v", thread, err)
		}
		return
	}
	if len(res.Data) == 0 {
		return
	}
	slices.Reverse(res.Data)
	s.resolveWaiters(thread, res.Data)
	s.callback(func() {
		if s.deps.OnTurns != nil {
			s.deps.OnTurns(ThreadTurns{Thread: thread, Turns: res.Data})
		}
	})
}
