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
// ErrDeliveryUnknown otherwise. Once the write has started, ctx is ignored and
// the send is bounded by its own timeouts.
func (s *Session) Send(ctx context.Context, id, text string) error {
	lk, thread, err := s.sendTarget(ctx, id)
	if err != nil {
		return fmt.Errorf("codexapp: send %s: %w", id, err)
	}
	s.mu.Lock()
	s.sent = s.sent.with(id, thread)
	s.mu.Unlock()

	writeCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	defer context.AfterFunc(s.ctx, cancel)()
	err = lk.conn.Call(writeCtx, "turn/start", map[string]any{
		"threadId":            thread,
		"clientUserMessageId": id,
		"input":               []any{map[string]any{"type": "text", "text": text, "text_elements": []any{}}},
	}, nil)
	var refused *RPCError
	switch {
	case err == nil:
		s.want(lk, thread)
		return nil
	case errors.Is(err, ErrNotSent):
		return err
	case errors.As(err, &refused):
		return fmt.Errorf("%w: %w", ErrNotSent, err)
	}
	s.want(lk, thread) // it may still turn up
	found, lookupErr := s.locate(writeCtx, id)
	if found {
		return nil
	}
	// lookupErr is deliberately not wrapped: it must not make this look like
	// ErrNotSent.
	return fmt.Errorf("%w: %w (lookup: %v)", ErrDeliveryUnknown, err, lookupErr)
}

// sendTarget is the connection and thread to send to. Every error from it
// wraps ErrNotSent.
func (s *Session) sendTarget(ctx context.Context, id string) (*link, string, error) {
	if id == "" {
		return nil, "", fmt.Errorf("%w: a message needs an id", ErrNotSent)
	}
	mode, err := s.Settled(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", ErrNotSent, err)
	}
	if mode == ModeDirect {
		return nil, "", fmt.Errorf("%w: the agent runs without an app-server", ErrNotSent)
	}
	lk := s.currentLink()
	if lk == nil || lk.conn.Err() != nil {
		return nil, "", fmt.Errorf("%w: not connected", ErrNotSent)
	}
	if err := ctx.Err(); err != nil {
		return nil, "", fmt.Errorf("%w: %w", ErrNotSent, err)
	}
	thread := lk.tracker.Current().Thread
	if thread == "" {
		return nil, "", fmt.Errorf("%w: no thread to send to", ErrNotSent)
	}
	return lk, thread, nil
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
