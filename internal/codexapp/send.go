package codexapp

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrDeliveryUnknown means the message was written, or partly written, and
// could not be found afterwards. It may have arrived: do not send or paste it
// again without checking.
var ErrDeliveryUnknown = errors.New("codexapp: delivery unknown")

const (
	// A message can take a moment to show up in the thread's items.
	lookupAttempts = 3
	lookupRetry    = 300 * time.Millisecond
	// sentHistory bounds how many sent messages remember their thread.
	sentHistory = 256
)

// Send gives text to the thread on screen, starting a turn when it is idle
// and steering the running one when it is busy. id must be unique to this
// message; it is how the message is found again.
//
// It waits, within ctx, for the session to settle. It returns nil once the
// message is accepted (or found after a dropped connection), an error wrapping
// ErrNotSent when it certainly did not arrive, and one wrapping
// ErrDeliveryUnknown otherwise.
//
// A thread with history can be refused while the TUI is still loading it, so
// an error reply for one is retried once this connection has resumed it,
// within ctx. Once the first write has started, ctx otherwise has no effect.
//
// Worst case, Send returns 15 s after the session has settled: 10 s for the
// writes and the wait between them, then 5 s to look for the message. With
// ctx's deadline on top, that is all it takes.
func (s *Session) Send(ctx context.Context, id, text string) error {
	lk, target, err := s.sendTarget(ctx, id)
	if err != nil {
		return fmt.Errorf("codexapp: send %s: %w", id, err)
	}
	s.mu.Lock()
	s.sent = s.sent.with(id, target.Thread)
	s.mu.Unlock()

	// Only Close cuts a send short.
	base, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	defer context.AfterFunc(s.ctx, cancel)()
	writeCtx, stopWrites := s.within(base, sendTimeout)
	defer stopWrites()
	loadCtx, stopLoading := s.within(writeCtx, resumeWait)
	defer stopLoading()

	start := func() error {
		return lk.conn.Call(writeCtx, "turn/start", map[string]any{
			"threadId":            target.Thread,
			"clientUserMessageId": id,
			"input":               []any{map[string]any{"type": "text", "text": text, "text_elements": []any{}}},
		}, nil)
	}
	err = start()
	var refused *RPCError
	if errors.As(err, &refused) && target.Used && s.waitLoaded(ctx, loadCtx, lk, target.Thread) {
		err = start() // the server said no the first time: this cannot duplicate
	}
	switch {
	case err == nil:
		s.want(lk, target.Thread)
		return nil
	case errors.Is(err, ErrNotSent):
		return err
	case errors.As(err, &refused):
		return fmt.Errorf("%w: %w", ErrNotSent, err)
	}
	s.want(lk, target.Thread) // it may still turn up
	found, lookupErr := s.locate(base, id)
	if found {
		return nil
	}
	// lookupErr is deliberately not wrapped: it must not make this look like
	// ErrNotSent.
	return fmt.Errorf("%w: %w (lookup: %v)", ErrDeliveryUnknown, err, lookupErr)
}

// waitLoaded waits for this connection's thread/resume of thread to succeed,
// which shows codex has it loaded. It gives up when either context ends, or
// the subscription or the connection does.
func (s *Session) waitLoaded(caller, limit context.Context, lk *link, thread string) bool {
	ctx, cancel := context.WithCancel(limit)
	defer cancel()
	defer context.AfterFunc(caller, cancel)()
	s.subscribe(lk, thread)
	for {
		done, pending, settled := lk.subscription(thread)
		if !pending {
			return done && ctx.Err() == nil && caller.Err() == nil
		}
		select {
		case <-settled:
		case <-ctx.Done():
			return false
		case <-lk.conn.Done():
			return false
		case <-lk.ctx.Done():
			return false
		}
	}
}

// sendTarget is the connection and thread to send to. Every error from it
// wraps ErrNotSent.
func (s *Session) sendTarget(ctx context.Context, id string) (*link, Current, error) {
	if id == "" {
		return nil, Current{}, fmt.Errorf("%w: a message needs an id", ErrNotSent)
	}
	mode, err := s.Settled(ctx)
	if err != nil {
		return nil, Current{}, fmt.Errorf("%w: %w", ErrNotSent, err)
	}
	if mode == ModeDirect {
		return nil, Current{}, fmt.Errorf("%w: the agent runs without an app-server", ErrNotSent)
	}
	lk := s.currentLink()
	if lk == nil || lk.conn.Err() != nil {
		return nil, Current{}, fmt.Errorf("%w: not connected", ErrNotSent)
	}
	if err := ctx.Err(); err != nil {
		return nil, Current{}, fmt.Errorf("%w: %w", ErrNotSent, err)
	}
	target := lk.tracker.Current()
	if target.Thread == "" {
		return nil, Current{}, fmt.Errorf("%w: no thread to send to", ErrNotSent)
	}
	return lk, target, nil
}

// sentMessages remembers which thread each message went to, newest last.
type sentMessages []struct{ id, thread string }

func (m sentMessages) with(id, thread string) sentMessages {
	kept := m[max(0, len(m)-sentHistory+1):]
	return append(kept[:len(kept):len(kept)], struct{ id, thread string }{id, thread})
}

func (m sentMessages) thread(id string) string {
	for i := len(m) - 1; i >= 0; i-- {
		if m[i].id == id {
			return m[i].thread
		}
	}
	return ""
}
