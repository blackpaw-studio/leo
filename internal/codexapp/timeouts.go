package codexapp

import (
	"context"
	"time"
)

const (
	// sendTimeout bounds every turn/start of one Send, and the wait between
	// them.
	sendTimeout = 10 * time.Second
	// resumeWait is how long into a send its thread may take to load before
	// the retry is given up, leaving the retry its share of sendTimeout.
	resumeWait = 7 * time.Second
	// lookupTimeout bounds one whole search for a message.
	lookupTimeout = 5 * time.Second
	// turnRereadMin and turnRereadMax pace the reads of a thread while
	// AwaitTurn's message has not shown up in it.
	turnRereadMin = 250 * time.Millisecond
	turnRereadMax = 4 * time.Second
)

// within returns a context that ends, as at a deadline, once d has passed on
// the session's clock.
func (s *Session) within(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(parent)
	expired := s.deps.After(d)
	go func() {
		select {
		case <-expired:
			cancel(context.DeadlineExceeded)
		case <-ctx.Done():
		}
	}()
	return ctx, func() { cancel(context.Canceled) }
}
