package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/blackpaw-studio/leo/internal/codexapp"
)

// CodexRouter reaches codex agents that run behind an app-server, by name. It
// implements web.CodexRouter.
type CodexRouter struct{ sv *Supervisor }

// CodexRouter returns the router over this supervisor's agents.
func (s *Supervisor) CodexRouter() CodexRouter { return CodexRouter{s} }

// codexSlotOf is name's app-server slot; nil when it has none.
func (s *Supervisor) codexSlotOf(name string) *codexSlot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if id := s.identities[name]; id != nil {
		return id.codex
	}
	return nil
}

// Routes reports whether name's launches run behind an app-server.
func (r CodexRouter) Routes(name string) bool { return r.sv.codexSlotOf(name) != nil }

// Attached reports whether name's current launch runs behind an app-server.
func (r CodexRouter) Attached(name string) bool {
	slot := r.sv.codexSlotOf(name)
	if slot == nil {
		return false
	}
	run := slot.current()
	return run != nil && run.mode() == codexapp.ModeAppServer
}

// Owns reports whether thread belongs to name's app-server.
func (r CodexRouter) Owns(name, thread string) bool {
	slot := r.sv.codexSlotOf(name)
	if slot == nil {
		return false
	}
	run := slot.current()
	return run != nil && run.session.Owns(thread)
}

// Send gives text to name under id, waiting within ctx for its session. An
// agent that is stopped may be restarting, so that includes waiting for its
// next one; one that stays down fails with agent.ErrAgentNotRunning.
func (r CodexRouter) Send(ctx context.Context, name, id, text string) error {
	for {
		slot, isRunning, spawned := r.sv.codexSlotOrSpawn(name)
		if isRunning && slot == nil {
			return fmt.Errorf("%w: %w", codexapp.ErrNotSent, errCodexDirect)
		}
		if slot != nil {
			if _, err := slot.send(ctx, id, text); !errors.Is(err, errCodexStopped) {
				return err
			}
		}
		select {
		case <-spawned:
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", codexapp.ErrNotSent, errCodexStopped)
		}
	}
}

// codexSlotOrSpawn is name's app-server slot, nil when it has none or is not
// running. spawned is closed when an agent is next started.
func (s *Supervisor) codexSlotOrSpawn(name string) (slot *codexSlot, isRunning bool, spawned <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.codex.spawned == nil {
		s.codex.spawned = make(chan struct{})
	}
	id := s.identities[name]
	if id == nil {
		return nil, false, s.codex.spawned
	}
	return id.codex, true, s.codex.spawned
}

// announceSpawnLocked wakes the senders waiting for an agent to start.
func (c *supervisorCodex) announceSpawnLocked() {
	if c.spawned != nil {
		close(c.spawned)
		c.spawned = nil
	}
}

// send returns the run that took the message.
func (s *codexSlot) send(ctx context.Context, id, text string) (*codexRun, error) {
	for {
		run, err := s.await(ctx)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", codexapp.ErrNotSent, err)
		}
		err = run.session.Send(ctx, id, text)
		if ctx.Err() == nil && errors.Is(err, codexapp.ErrNotSent) && errors.Is(err, codexapp.ErrSessionClosed) {
			continue // its launch ended first; the next one can take it
		}
		return run, err
	}
}

// Ready waits until name's conversation can be asked, or until it is known
// that it will not be: once the agents of the previous daemon are restored,
// one without a launch is not coming up.
func (r CodexRouter) Ready(ctx context.Context, name string) error {
	select {
	case <-r.sv.restored:
	case <-ctx.Done():
		return ctx.Err()
	}
	for {
		slot := r.sv.codexSlotOf(name)
		if slot == nil {
			return errCodexStopped
		}
		run, err := slot.await(ctx)
		if err != nil {
			return err
		}
		mode, err := run.session.Settled(ctx)
		switch {
		case errors.Is(err, codexapp.ErrSessionClosed) && ctx.Err() == nil:
			continue
		case err != nil:
			return err
		case mode != codexapp.ModeAppServer:
			return errCodexDirect
		}
		return nil
	}
}

// Locate reports whether the message with id is in name's conversation.
func (r CodexRouter) Locate(ctx context.Context, name, id string) (bool, error) {
	slot := r.sv.codexSlotOf(name)
	if slot == nil {
		return false, errCodexStopped
	}
	run, err := slot.await(ctx)
	if err != nil {
		return false, err
	}
	return run.session.Locate(ctx, id)
}

// OnTurns registers fn for every agent's turns and has them read once now.
func (r CodexRouter) OnTurns(fn func(agent string, turns codexapp.ThreadTurns)) {
	r.sv.mu.Lock()
	r.sv.codex.onTurns = fn
	slots := make([]*codexSlot, 0, len(r.sv.identities))
	for _, id := range r.sv.identities {
		if id.codex != nil {
			slots = append(slots, id.codex)
		}
	}
	r.sv.mu.Unlock()
	for _, slot := range slots {
		if run := slot.current(); run != nil {
			run.session.Rescan()
		}
	}
}

// reportCodexTurns hands turns to the registered handler, under the agent's
// current name.
func (s *Supervisor) reportCodexTurns(id *procIdentity, turns codexapp.ThreadTurns) {
	s.mu.RLock()
	fn := s.codex.onTurns
	s.mu.RUnlock()
	if fn != nil {
		fn(id.Name(), turns)
	}
}

// MarkRestored says that every agent the previous daemon left has been
// restored, or given up on. Only the first call counts.
func (s *Supervisor) MarkRestored() { s.restoredOnce.Do(func() { close(s.restored) }) }
