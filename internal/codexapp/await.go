package codexapp

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

var errNoAppServer = errors.New("codexapp: the agent runs without an app-server")

type waiter struct {
	id, thread string
	done       chan awaitedTurn // buffered; sent at most once
}

type awaitedTurn struct {
	turn   Turn
	opened bool
}

// AwaitTurn follows the turn that took in the message with id, in the thread
// Send gave it to. opened says the message started that turn: it then returns
// as soon as that is known, with the turn possibly still running. A message
// that steered a running turn returns only once the turn has finished.
//
// It waits as long as ctx allows. Cancelling it leaves the turn running. Do
// not call it from a Deps callback: that would block the reads it waits for.
func (s *Session) AwaitTurn(ctx context.Context, id string) (turn Turn, opened bool, err error) {
	mode, err := s.Settled(ctx)
	if err != nil {
		return Turn{}, false, err
	}
	if mode == ModeDirect {
		return Turn{}, false, errNoAppServer
	}
	current := s.Current().Thread
	w := &waiter{id: id, done: make(chan awaitedTurn, 1)}
	s.mu.Lock()
	if w.thread = s.sent.thread(id); w.thread == "" {
		w.thread = current
	}
	s.waiters[w] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.waiters, w)
		s.mu.Unlock()
	}()
	if lk := s.currentLink(); lk != nil {
		s.want(lk, w.thread)
	}
	select {
	case got := <-w.done:
		return got.turn, got.opened, nil
	case <-ctx.Done():
		return Turn{}, false, fmt.Errorf("codexapp: await turn of %s: %w", id, ctx.Err())
	case <-s.gone:
		return Turn{}, false, errNoAppServer
	case <-s.ctx.Done():
		return Turn{}, false, ErrSessionClosed
	}
}

// resolveWaiters answers those whose message is in one of thread's turns.
func (s *Session) resolveWaiters(thread string, turns []Turn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for w := range s.waiters {
		if w.thread != thread {
			continue
		}
		for _, turn := range slices.Backward(turns) {
			if !turn.Has(w.id) {
				continue
			}
			if opened := turn.OpenedBy(w.id); opened || turn.Finished() {
				w.done <- awaitedTurn{turn: turn, opened: opened}
				delete(s.waiters, w)
			}
			break
		}
	}
}
