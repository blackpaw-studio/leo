package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/blackpaw-studio/leo/internal/codexapp"
	"github.com/blackpaw-studio/leo/internal/harness"
	"github.com/blackpaw-studio/leo/internal/session"
)

// codexTaskSettle is how long a task waits for its agent's app-server, which
// the ensure step may only just have started, before it is pasted.
const codexTaskSettle = time.Minute

// taskInject delivers a persistent task's prompt to the agent in a tmux
// session. A nil result means its hooks will report the turn's end; an error
// ends the task without interrupting the agent.
type taskInject func(ctx context.Context, session, prompt string) (*harness.Result, error)

// codexTaskInjector gives the task to its agent's app-server when it runs
// behind one, and otherwise, or when that certainly did not take it, to next.
//
// A prompt that opened its own turn is left to the hooks, as after a paste.
// One that joined a running turn gets no hook of its own, so this waits for
// that turn to end and returns its result. The turn is not the task's to
// interrupt: running out of time there is an error.
func (s *Supervisor) codexTaskInjector(next taskInject) taskInject {
	return func(ctx context.Context, tmuxSession, prompt string) (*harness.Result, error) {
		slot := s.codexSlotOfSession(tmuxSession)
		if slot == nil {
			return next(ctx, tmuxSession, prompt)
		}
		id := "task-" + session.NewID()
		sendCtx, cancel := context.WithTimeout(ctx, codexTaskSettle)
		defer cancel()
		run, err := slot.send(sendCtx, id, prompt)
		switch {
		case err == nil:
			return awaitCodexTask(ctx, run, id)
		case !errors.Is(err, codexapp.ErrNotSent):
			return nil, fmt.Errorf("the task may have arrived, so it was not pasted: %w", err)
		case ctx.Err() != nil:
			return nil, ctx.Err()
		}
		fmt.Fprintf(os.Stderr, "codex: %s did not take the task prompt over its app-server, pasting it: %v\n", tmuxSession, err)
		return next(ctx, tmuxSession, prompt)
	}
}

func awaitCodexTask(ctx context.Context, run *codexRun, id string) (*harness.Result, error) {
	thread := run.session.Current().Thread
	turn, opened, err := run.session.AwaitTurn(ctx, id)
	switch {
	case err != nil:
		return nil, fmt.Errorf("the prompt was delivered, but its turn was not seen to end: %w", err)
	case opened:
		return nil, nil
	case turn.Status == codexapp.TurnCompleted:
		return &harness.Result{SessionID: thread, Text: turn.FinalText()}, nil
	}
	reason := "turn failed" // as ObserveTurn words them
	if turn.Status == codexapp.TurnInterrupted {
		reason = "interrupted"
	}
	return &harness.Result{SessionID: thread, IsError: true, Errors: []string{reason}}, nil
}

// codexSlotOfSession is the app-server slot of the agent in tmuxSession; nil
// when it has none.
func (s *Supervisor) codexSlotOfSession(tmuxSession string) *codexSlot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, id := range s.identities {
		if id.SessionName() == tmuxSession {
			return id.codex
		}
	}
	return nil
}
