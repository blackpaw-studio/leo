package turns

import (
	"context"
	"errors"
	"fmt"

	"github.com/blackpaw-studio/leo/internal/bgshell"
	"github.com/blackpaw-studio/leo/internal/observe"
)

// Event is one turn hook of a supervised agent.
type Event struct {
	Agent string
	Kind  string // the hook_event_name
	// Prompt is the submitted text, on a UserPromptSubmit.
	Prompt string
	// Key is the harness's id for the turn, when it has one. A prompt queued
	// into a running turn carries that turn's.
	Key string
}

// endOutcomes are the hooks that end a turn.
var endOutcomes = map[string]Outcome{
	"Stop":        OutcomeCompleted,
	"Interrupt":   OutcomeInterrupted,
	"StopFailure": OutcomeFailed,
}

// Observe follows one hook. A turn's start is recorded before it returns, as
// the harness waits for it before running the prompt; its end in the
// background.
func (s *Service) Observe(ev Event) {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return
	}
	outcome, ends := endOutcomes[ev.Kind]
	switch {
	case ends:
		s.endTurn(ev.Agent, outcome)
	case ev.Kind == "UserPromptSubmit":
		s.startTurn(ev)
	case ev.Kind == "SessionEnd":
		s.clearWorking(ev.Agent)
	}
}

// AgentGone notes that an agent was stopped or deleted. Its open turn can't
// go on; the next start closes it.
func (s *Service) AgentGone(name string) {
	s.clearWorking(name)
	at := s.stamp()
	s.mu.Lock()
	defer s.mu.Unlock()
	if st := s.agents[name]; st != nil && st.open != nil && st.stopped == nil {
		st.stopped = &stop{outcome: OutcomeInterrupted, at: at}
	}
}

func (s *Service) clearWorking(agent string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.working, agent)
}

// lookup finds a hook's agent, logging why it can't.
func (s *Service) lookup(name string) (AgentInfo, bool) {
	info, ok, err := s.Agents.Lookup(name)
	if err != nil {
		s.Logf("turns: looking up %q: %v", name, err)
	}
	return info, ok && err == nil
}

// startTurn records the start of a turn within the budgets: with a snapshot,
// or failing that on top of what the last turn left.
func (s *Service) startTurn(ev Event) {
	info, ok := s.lookup(ev.Agent)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.Budget)
	defer cancel()
	root := s.rootOf(ctx, info.Workspace)
	s.markWorking(ev.Agent, root)
	s.mu.Lock()
	st := s.agent(ev.Agent)
	following := st.open != nil || st.ending != nil
	s.mu.Unlock()
	if info.unsupported() != nil {
		if following {
			s.startUnrecorded(st, ev.Agent, info)
		}
		return
	}
	unlock, err := st.starting.lock(ctx)
	if err != nil {
		return // a retry of a submit still being recorded
	}
	defer unlock()
	if root == "" {
		root = info.Workspace // git didn't say in time
	}
	skip := s.tooSlowToStart(root)
	if !skip {
		err = s.begin(ctx, st, ev, info, false)
		var unsupported *UnsupportedError
		if err == nil || errors.As(err, &unsupported) {
			return
		}
		s.noteFailedStart(root, err)
		s.Logf("turns: start snapshot for %q failed, using what its last turn left: %v", ev.Agent, err)
	}
	fallbackCtx, cancelFallback := context.WithTimeout(context.Background(), s.FallbackBudget)
	defer cancelFallback()
	if err := s.begin(fallbackCtx, st, ev, info, true); err != nil {
		if !skip {
			s.Logf("turns: turn of %q not recorded: %v", ev.Agent, err)
		}
		s.startUnrecorded(st, ev.Agent, info)
	}
}

// tooSlowToStart reports whether root's start snapshots timed out so often that
// a turn start shouldn't wait for another one now.
func (s *Service) tooSlowToStart(root string) bool {
	now := s.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	slow := s.slowStarts[root]
	return slow.failures >= maxStartFailures && now.Before(slow.retryAt)
}

// noteFailedStart counts a start snapshot that ran out of time. Other failures
// don't hold the prompt up. begin clears the count.
func (s *Service) noteFailedStart(root string, err error) {
	if !errors.Is(err, context.DeadlineExceeded) {
		return
	}
	now := s.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	slow := slowStart{failures: s.slowStarts[root].failures + 1, retryAt: now.Add(startCooldown)}
	s.slowStarts[root] = slow
	if slow.failures == maxStartFailures {
		s.Logf("turns: %q is too slow to snapshot when a turn starts; trying only every %v until one makes it in %v",
			root, startCooldown, s.Budget)
	}
}

// startUnrecorded notes that agent began a turn there is no base for. The turn
// before it, if still open, can't be closed from here on. That holds in memory
// at once; a ref carries it over a daemon restart.
func (s *Service) startUnrecorded(st *agentState, agent string, info AgentInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st.unrecorded = true
	st.open, st.stopped = nil, nil
	ending := st.ending
	if ending != nil {
		ending.cancel()
	}
	if s.closed {
		return
	}
	s.pending.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), operationTimeout)
		defer cancel()
		if ending != nil {
			<-ending.done
		}
		var unsupported *UnsupportedError
		if err := s.markLost(ctx, st, agent, info); err != nil && !errors.As(err, &unsupported) {
			s.Logf("turns: marking the open turn of %q lost: %v", agent, err)
		}
	})
}

// markLost writes the ref for startUnrecorded, unless a start was recorded in
// the meantime.
func (s *Service) markLost(ctx context.Context, st *agentState, agent string, info AgentInfo) error {
	unlock, err := st.starting.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if !s.isUnrecorded(st) {
		return nil
	}
	r, err := openRepo(ctx, s.Runner, info.Workspace, s.Logf)
	if err != nil {
		return err
	}
	h, err := r.load(ctx, agent)
	if err != nil {
		return err
	}
	last, ok := h.newest()
	if !ok || last.end != nil || last.lost {
		return nil
	}
	if err := r.updateRefs(ctx, createRef(agent, last.seq, refLost, last.base.commit)); err != nil {
		return err
	}
	s.publish(agent)
	return nil
}

func (s *Service) isUnrecorded(st *agentState) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return st.unrecorded
}

// begin writes a new turn's base, unless the submit belongs to the turn
// already open. The fallback takes no snapshot and doesn't wait for the work
// tree's lock.
func (s *Service) begin(ctx context.Context, st *agentState, ev Event, info AgentInfo, fallback bool) error {
	r, err := openRepo(ctx, s.Runner, info.Workspace, s.Logf)
	if err != nil {
		return err
	}
	if err := s.recoverOpen(ctx, r, st, ev.Agent); err != nil {
		return err
	}
	if s.belongsToOpenTurn(st, ev, r.root) {
		return nil
	}
	unrecorded := s.isUnrecorded(st)
	if fallback && unrecorded {
		return errors.New("the turn before it wasn't recorded")
	}
	if err := s.settle(ctx, st, fallback); err != nil {
		return err
	}
	if !fallback {
		unlock, err := s.lockRoot(ctx, r.root)
		if err != nil {
			return fmt.Errorf("waiting for the work tree: %w", err)
		}
		defer unlock()
	}
	h, err := r.load(ctx, ev.Agent)
	if err != nil {
		return err
	}
	release, err := r.quarantine(ctx)
	if err != nil {
		return err
	}
	defer release()
	baseline, snap := BaselinePrompt, snapshot{}
	if fallback {
		var ok bool
		if snap, ok = leftBehind(h); !ok {
			return errors.New("no finished turn before it to start from")
		}
		baseline = BaselinePreviousEnd
	} else if snap, err = r.snapshotTree(ctx); err != nil {
		return err
	}
	meta := baseMeta{
		V: metaVersion, Seq: h.next(), Agent: ev.Agent, StartedAt: s.stamp(), Key: ev.Key, Root: r.root,
		PromptPreview: observe.ClampPreview(ev.Prompt), Baseline: baseline, Expired: undoneSeqs(h), Missing: snap.missing,
	}
	commit, err := r.commitMeta(ctx, snap.tree, meta)
	if err != nil {
		return err
	}
	updates := []refUpdate{createRef(ev.Agent, meta.Seq, refBase, commit)}
	// A last turn that never got its end ends here, unless an unrecorded one
	// came between. The fallback has no tree for it, and only runs when there
	// is no such turn.
	if last, ok := h.newest(); ok && last.end == nil && unrecorded {
		updates = append(updates, h.drop(last.seq)...)
	} else if ok && last.end == nil {
		end, err := s.commitEnd(ctx, r, st, ev.Agent, last, snap)
		if err != nil {
			return err
		}
		updates = append(updates, end)
		updates = append(updates, h.prune()...)
	}
	if err := r.keepObjects(); err != nil {
		return err
	}
	if err := r.updateRefs(ctx, updates...); err != nil {
		return err
	}
	s.mu.Lock()
	st.open = &openTurn{seq: meta.Seq, key: ev.Key, root: r.root, shared: s.othersWorkingLocked(ev.Agent, r.root)}
	st.stopped, st.unrecorded = nil, false
	if !fallback {
		delete(s.slowStarts, r.root)
		delete(s.slowStarts, info.Workspace)
	}
	s.mu.Unlock()
	s.publish(ev.Agent)
	return nil
}

// recoverOpen picks up the turn a previous daemon left open. Who else worked
// beside it is unknown, so it counts as shared.
func (s *Service) recoverOpen(ctx context.Context, r *repo, st *agentState, agent string) error {
	s.mu.Lock()
	loaded := st.loaded
	s.mu.Unlock()
	if loaded {
		return nil
	}
	h, err := r.load(ctx, agent)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if st.loaded {
		return nil
	}
	st.loaded = true
	last, ok := h.newest()
	if ok && last.lost {
		st.unrecorded = true
	}
	if ok && last.end == nil && !st.unrecorded {
		st.open = &openTurn{seq: last.seq, key: last.baseMeta.Key, root: r.root, shared: true}
	} else {
		st.stopped = nil
	}
	return nil
}

// belongsToOpenTurn reports whether a submit is part of the open turn rather
// than a new one: a retry, a prompt queued into it, or one the harness
// submitted itself. A submit under another id means the open turn's end hook
// was lost.
func (s *Service) belongsToOpenTurn(st *agentState, ev Event, root string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st.open == nil || st.open.root != root || st.stopped != nil {
		return false
	}
	return ev.Key == "" || st.open.key == "" || ev.Key == st.open.key || bgshell.IsHarnessInjection(ev.Prompt)
}

// settle waits for the last turn's end snapshot. With stop set it cancels it
// first: from here on it would record the new turn's edits.
func (s *Service) settle(ctx context.Context, st *agentState, stop bool) error {
	s.mu.Lock()
	ending := st.ending
	s.mu.Unlock()
	if ending == nil {
		return nil
	}
	if stop {
		ending.cancel()
	}
	select {
	case <-ending.done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("waiting for the last turn's end: %w", ctx.Err())
	}
}

// leftBehind is what the last turn left on disk: its end, or after undos the
// base of the turn undone last.
func leftBehind(h history) (snap snapshot, ok bool) {
	if undone, ok := h.find(redoableSeq(h.turns)); ok {
		return snapshot{undone.base.tree, undone.baseMeta.Missing}, true
	}
	last, ok := h.newest()
	if !ok || last.end == nil {
		return snapshot{}, false
	}
	return snapshot{last.end.tree, last.endMeta.Missing}, true
}

func undoneSeqs(h history) []int {
	var seqs []int
	for _, r := range h.turns {
		if r.undone() {
			seqs = append(seqs, r.seq)
		}
	}
	return seqs
}

// endTurn notes the end of the open turn and takes its end snapshot in the
// background.
func (s *Service) endTurn(agent string, outcome Outcome) {
	info, ok := s.lookup(agent)
	if !ok {
		return
	}
	rootCtx, cancelRoot := context.WithTimeout(context.Background(), s.Budget)
	defer cancelRoot()
	s.markIdle(agent, s.rootOf(rootCtx, info.Workspace))
	if info.unsupported() != nil {
		return
	}
	at := s.stamp()
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.agent(agent)
	if s.closed || st.ending != nil || st.unrecorded || (st.loaded && st.open == nil) {
		return
	}
	if st.stopped == nil {
		st.stopped = &stop{outcome: outcome, at: at}
	}
	ctx, cancel := context.WithTimeout(context.Background(), operationTimeout)
	e := &ending{cancel: cancel, done: make(chan struct{})}
	st.ending = e
	s.pending.Go(func() {
		defer cancel()
		err := s.finish(ctx, st, agent, info)
		s.mu.Lock()
		st.ending = nil
		s.mu.Unlock()
		close(e.done)
		var unsupported *UnsupportedError
		if err != nil && !errors.As(err, &unsupported) {
			s.Logf("turns: end snapshot for %q failed: %v", agent, err)
		}
	})
}

// finish writes the open turn's end.
func (s *Service) finish(ctx context.Context, st *agentState, agent string, info AgentInfo) error {
	r, err := openRepo(ctx, s.Runner, info.Workspace, s.Logf)
	if err != nil {
		return err
	}
	if err := s.recoverOpen(ctx, r, st, agent); err != nil {
		return err
	}
	unlock, err := s.lockRoot(ctx, r.root)
	if err != nil {
		return fmt.Errorf("waiting for the work tree: %w", err)
	}
	defer unlock()
	h, err := r.load(ctx, agent)
	if err != nil {
		return err
	}
	last, ok := h.newest()
	if !ok || last.end != nil || s.isUnrecorded(st) {
		s.clearOpen(st)
		return nil
	}
	release, err := r.quarantine(ctx)
	if err != nil {
		return err
	}
	defer release()
	snap, err := r.snapshotTree(ctx)
	if err != nil {
		return err
	}
	end, err := s.commitEnd(ctx, r, st, agent, last, snap)
	if err != nil {
		return err
	}
	if err := r.keepObjects(); err != nil {
		return err
	}
	if err := r.updateRefs(ctx, append(h.prune(), end)...); err != nil {
		return err
	}
	s.clearOpen(st)
	s.publish(agent)
	return nil
}

func (s *Service) clearOpen(st *agentState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st.open, st.stopped = nil, nil
}

// commitEnd commits snap as last's end and returns the ref update that
// records it. Without an end hook the turn was interrupted, and ends now.
func (s *Service) commitEnd(ctx context.Context, r *repo, st *agentState, agent string, last record, snap snapshot) (refUpdate, error) {
	ended := stop{outcome: OutcomeInterrupted, at: s.stamp()}
	s.mu.Lock()
	if st.stopped != nil {
		ended = *st.stopped
	}
	// A turn this daemon didn't see start may have been shared.
	shared := st.open == nil || st.open.seq != last.seq || st.open.shared
	s.mu.Unlock()
	base := last.baseMeta
	commit, err := r.commitMeta(ctx, snap.tree, endMeta{
		V: metaVersion, Seq: last.seq, Agent: agent, StartedAt: base.StartedAt, EndedAt: ended.at,
		Outcome: ended.outcome, PromptPreview: base.PromptPreview, Baseline: base.Baseline, Root: r.root,
		Shared:  shared || s.dispatchWorked(ctx, r.root, base.StartedAt, ended.at),
		Missing: snap.missing,
	})
	return createRef(agent, last.seq, refEnd, commit), err
}
