package consult

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/blackpaw-studio/leo/internal/bridge"
)

// steerHarness is the one harness whose sessions take a message mid-turn.
const steerHarness = "claude"

// steeringRuntime is the optional runtime capability a steer needs: handing
// text to a pane whose turn is running. arm marks the steer sent once the
// runtime has committed to it. acked reports that the runtime itself saw the
// steer taken (a bridge ack); otherwise the session's submit is the ack. A
// runtime without it cannot steer.
type steeringRuntime interface {
	Steer(ctx context.Context, paneID, text string, arm func() error) (acked bool, err error)
}

var (
	// ErrSteerUnsupported refuses a steer the session's claude cannot take
	// mid-turn (the mod's submit rejects wait:false).
	ErrSteerUnsupported = errors.New("steering is not supported by this claude version")
	// errSteerUnacked is a bridged steer the mod never acked: it was
	// withdrawn, so it is safe to retry.
	errSteerUnacked = errors.New("the leo bridge did not ack the steer; it was withdrawn")
	// errSteerMayHaveRun is a bridged steer the mod never acked after the
	// hub had written it to the mod's stream: the mod may still submit it,
	// so a retry could run it twice.
	errSteerMayHaveRun = errors.New("the leo bridge did not ack the steer after receiving it")
)

// steerUndeliveredText is the result of a steer that was never delivered.
const steerUndeliveredText = "this steer was not delivered: it is safe to retry"

// A steer's lifecycle (Turn.Steer), by Delivered and SteerFate:
//
//	unseen   !Delivered: sent, not yet acked (s.pendingSteer). No turn's
//	         own; no Stop is its.
//	riding   Delivered, no fate: acked, queued in the turn it steered
//	         (SteeredInto). Still no turn of its own: never a working turn,
//	         never steered into, never a Stop's owner.
//	folded   SteerFate folded: seen at a tool boundary of the turn it
//	         steered; it closed with that turn's Stop.
//	drained  SteerFate drained: that turn ended first, so the session runs
//	         it as a turn of its own. From here it is an ordinary working
//	         turn, and owns the Stop that ends it.
const (
	steerFolded  = "folded"
	steerDrained = "drained"
)

// working reports a turn the harness is executing: a user's, a delivered
// sent turn, or a steer the session runs as its own turn. A steer still
// riding the turn it steered is not one.
func (t Turn) working() bool {
	if t.Source == TurnSourceUser {
		return true
	}
	return t.Delivered && (!t.Steer || t.SteerFate == steerDrained)
}

// ridingSteer reports an open steer that was delivered into a turn but has
// not been seen to fold or drain.
func (t Turn) ridingSteer() bool {
	return t.Steer && t.Outcome == "" && t.Delivered && t.SteerFate == ""
}

// openSteerOutside reports an open steer that is not a working turn
// (unseen or riding): no Stop and no fallback may treat it as running.
func (t Turn) openSteerOutside() bool {
	return t.Steer && t.Outcome == "" && !t.working()
}

// sendSteerLocked sends message into the turn s is running instead of
// refusing the send. The caller holds d.mu, which this releases. A steer
// opens no harness turn and holds no slot: it rides the running turn's, and
// opens no orchestrator turn that could displace an earlier one.
func (d *Dispatcher) sendSteerLocked(ctx context.Context, s *runState, message string) (SendResult, error) {
	if h := s.record.Harness; h != steerHarness {
		d.mu.Unlock()
		return SendResult{}, fmt.Errorf("dispatch is running; steering is not supported for %s", h)
	}
	// Nothing is working: the run reads running only because a sent turn has
	// yet to start, so there is no turn to steer.
	steered := lastWorkingTurnLocked(s)
	if startPendingLocked(s) || steered == nil {
		d.mu.Unlock()
		return SendResult{}, errors.New("dispatch is running")
	}
	if s.pendingSteer != "" {
		d.mu.Unlock()
		return SendResult{}, errors.New("a steer is already pending; wait and retry")
	}
	if f, ok := d.interactiveRuntime.(messageFramer); ok {
		// Framed exactly as a follow-up: the steer's submit echoes the
		// framed text, which is what it is matched by.
		message = f.FrameMessage(s.record.PaneID, message)
	}
	t := d.openSteerLocked(s, message, steered.TurnID)
	d.persistLocked(s, "turn")
	d.mu.Unlock()
	return d.deliverSteer(ctx, s, t.TurnID, steered.TurnID, message)
}

// openSteerLocked appends the turn a steer resolves as. Unlike an
// openTurnLocked follow-up it expires no earlier orchestrator turn, takes no
// slot and queues for none.
func (d *Dispatcher) openSteerLocked(s *runState, text, steeredInto string) *Turn {
	t := d.newTurnLocked(s, TurnSourceOrchestrator, text, false)
	t.Steer, t.SteeredInto = true, steeredInto
	s.record.Turns = append(s.record.Turns, t)
	s.pendingSteer = t.TurnID
	d.recomputeStatusLocked(s, d.now())
	return &s.record.Turns[len(s.record.Turns)-1]
}

// endedSteerText is the result of a steer its run ended on before its
// session was seen to take it. Like an unseen follow-up it claims no more
// than that: a paste can land unseen.
func endedSteerText(text, cause string) string {
	return fmt.Sprintf("%s before this steer was seen to run: it may not have run. It began: %q", cause, previewRunes(text, undeliveredPreviewRunes))
}

// deliverSteer hands message to the run's pane as steer turnID. A steer the
// runtime cannot take resolves rejected; one it takes stays open until the
// session is seen to enter it or the run ends.
func (d *Dispatcher) deliverSteer(ctx context.Context, s *runState, turnID, steeredInto, message string) (SendResult, error) {
	commandID := bridge.NewCommandID()
	d.mu.Lock()
	pane := s.record.PaneID
	rt, _ := d.interactiveRuntime.(steeringRuntime)
	d.setCommandIDLocked(s, turnID, commandID)
	d.mu.Unlock()
	result := SendResult{TurnID: turnID, SteeredInto: steeredInto}
	if rt == nil {
		d.mu.Lock()
		d.closeTurnLocked(s, turnID, TurnRejected, "steering is not supported by this runtime")
		d.mu.Unlock()
		return result, errors.New("steering is not supported by this runtime")
	}
	acked, err := rt.Steer(withCommandID(ctx, commandID), pane, message, func() error {
		d.mu.Lock()
		defer d.mu.Unlock()
		if s.record.Status == StatusSettling || s.record.Status.Terminal() || turnByID(s.record, turnID).Outcome != "" {
			return errors.New("dispatch settled during steer")
		}
		d.armTurnLocked(s, turnID)
		d.persistLocked(s, "turn")
		return nil
	})
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case err == nil:
	case errors.Is(err, errSteerUnacked):
		d.closeTurnLocked(s, turnID, TurnLost, steerUndeliveredText)
		return result, fmt.Errorf("%s: %w", steerUndeliveredText, err)
	case errors.Is(err, errSteerMayHaveRun):
		text := endedSteerText(message, "the leo bridge received it but never acked it")
		d.closeTurnLocked(s, turnID, TurnLost, text)
		return result, fmt.Errorf("%s; do not re-send it blindly: %w", text, err)
	case d.daemonCtx.Err() != nil:
		// The daemon shut down while the steer was in the pane's hands:
		// it may have landed, so it is lost, not rejected.
		d.closeTurnLocked(s, turnID, TurnLost, endedSteerText(message, "the daemon shut down"))
		return result, err
	default:
		d.closeTurnLocked(s, turnID, TurnRejected, err.Error())
		return result, err
	}
	if !acked {
		// A paste, armed before its Enter, is acked by the submit that
		// follows at once.
		if i := turnIndexByID(s.record.Turns, turnID); i >= 0 && !s.record.Turns[i].Delivered && !s.record.Turns[i].armedAt.IsZero() {
			s.record.Turns[i].steerAckDue = d.now().Add(ackTimeout)
		}
	}
	if acked && turnByID(s.record, turnID).Outcome == "" {
		// The runtime saw the steer taken: it rides the turn it steered,
		// unless that turn already closed without placing it.
		if t := d.deliverTurnLocked(s, turnID, ""); t != nil {
			d.persistTurnLocked(s, *t)
			if t.ridingSteer() && turnByID(s.record, t.SteeredInto).Outcome != "" {
				d.loseOrphanedSteerLocked(s, *t)
			}
		}
	}
	result.Delivered = turnByID(s.record, turnID).Delivered
	return result, nil
}

// expireUnseenSteerLocked resolves the run's unseen steer lost once its ack
// window has passed with no submit seen: it was not delivered, so it is
// safe to retry. A steer still in the runtime's hands (a bridge waiting on
// its ack) has no window yet.
func (d *Dispatcher) expireUnseenSteerLocked(s *runState, now time.Time) {
	i := turnIndexByID(s.record.Turns, s.pendingSteer)
	if i < 0 {
		return
	}
	t := s.record.Turns[i]
	if t.Outcome != "" || t.Delivered || t.steerAckDue.IsZero() || now.Before(t.steerAckDue) {
		return
	}
	d.closeTurnLocked(s, t.TurnID, TurnLost, steerUndeliveredText)
}

// pendingSteerMatchingLocked is the run's unseen steer when norm, a
// normalized submit, is its text.
func pendingSteerMatchingLocked(s *runState, norm string) *Turn {
	i := turnIndexByID(s.record.Turns, s.pendingSteer)
	if i < 0 {
		return nil
	}
	if t := &s.record.Turns[i]; t.Outcome == "" && !t.Delivered && normalizePrompt(t.Text) == norm {
		return t
	}
	return nil
}

// noteSubmittedLocked places t, a sent turn an id-less submit just
// delivered. Tools open in an earlier turn are over, unless t is a steer
// queued into the turn still running; one submitted with nothing running
// is a turn of its own.
func (d *Dispatcher) noteSubmittedLocked(s *runState, t *Turn) {
	if t.Steer && t.SteerFate == "" {
		if hasWorkingTurnLocked(s) {
			return
		}
		d.markDrainedLocked(s, t)
		d.recomputeStatusLocked(s, d.now())
	}
	s.record.OpenTools = nil
}

// settleSteersOnStopLocked places the steers riding the turns in into, on
// a Stop of theirs. Folded ones are marked so: they close with the turn they
// folded into, when it closes (a Stop may only pause it on background work;
// see resolveFoldedSteersLocked). It returns the drained ones, which the
// caller marks once those turns are closed: the session runs each next, as
// a turn of its own.
func (d *Dispatcher) settleSteersOnStopLocked(s *runState, event string, into []string, folds steerFolds) []string {
	if event == "interrupt" {
		// The turn ended early: a steer it never took went with it (the
		// mod's submit resolves {drop}, whose report is then moot).
		d.interruptRidingSteersLocked(s, into)
		return nil
	}
	if event != "stop" {
		return nil
	}
	var drained []string
	for i := range s.record.Turns {
		t := &s.record.Turns[i]
		if !t.Steer || t.Outcome != "" || t.SteerFate != "" || !slices.Contains(into, t.SteeredInto) {
			continue
		}
		folded, known := folds[t.TurnID]
		if !t.Delivered {
			// Unseen until now; a turn that names it folded took it (its
			// ack is still on the way).
			if !known || !folded {
				continue
			}
			d.deliverTurnLocked(s, t.TurnID, "")
		}
		if known && !folded {
			// It runs a whole turn next: it takes the slot of the turn
			// it steered before that turn's close frees it.
			d.moveSlotToSteerLocked(s, t)
			drained = append(drained, t.TurnID)
			continue
		}
		t.SteerFate = steerFolded
	}
	s.drainingSteers = append(s.drainingSteers, drained...)
	return drained
}

// resolveSteersOfLocked closes the steers left on turn into, which just
// closed with outcome and text, by whatever path. Folded ones resolve with
// its final result; the caller runs this before the turn's completion is
// recorded, so that completion can name them (see completionHeader). One
// still riding it, never seen to fold or drain, would otherwise hold the run
// running for good: it resolves lost, as may have run. A drained steer is a
// turn of its own, and an unseen one still has its ack window.
func (d *Dispatcher) resolveSteersOfLocked(s *runState, into string, outcome TurnOutcome, text string) {
	for i := range s.record.Turns {
		t := s.record.Turns[i]
		if !t.Steer || t.Outcome != "" || t.SteeredInto != into || slices.Contains(s.drainingSteers, t.TurnID) {
			continue
		}
		switch {
		case t.SteerFate == steerFolded:
			d.closeTurnLocked(s, t.TurnID, outcome, text)
		case t.ridingSteer():
			d.loseOrphanedSteerLocked(s, t)
		}
	}
}

// loseOrphanedSteerLocked resolves t, a steer riding a turn that closed
// without placing it, lost: it may still have run.
func (d *Dispatcher) loseOrphanedSteerLocked(s *runState, t Turn) {
	d.closeTurnLocked(s, t.TurnID, TurnLost, endedSteerText(t.Text, fmt.Sprintf("the turn it steered (%s) ended", t.SteeredInto)))
}

// drainSteersLocked marks steers the session runs as their own turns: they
// work from here, and own the Stop that ends them.
func (d *Dispatcher) drainSteersLocked(s *runState, ids []string) {
	if len(ids) == 0 {
		return
	}
	s.drainingSteers = slices.DeleteFunc(s.drainingSteers, func(id string) bool { return slices.Contains(ids, id) })
	for _, id := range ids {
		if i := turnIndexByID(s.record.Turns, id); i >= 0 && s.record.Turns[i].ridingSteer() {
			d.markDrainedLocked(s, &s.record.Turns[i])
		}
	}
	old := s.record.Status
	d.recomputeStatusLocked(s, d.now())
	s.record.startActive(d.now())
	if s.record.Status != old {
		d.persistLocked(s, "status")
	} else {
		d.persistLocked(s, "")
	}
}

// adoptSteerStopLocked binds key, a shell-hook Stop's id no submit
// announced, to the steer it ends: a drained steer no id names yet (claude
// fires no submit for a queued prompt it runs next), else a steer still
// riding its turn. The latter means the turn it steered ended with no Stop
// of its own, as an Escape does (claude then runs the queued steer next):
// that turn closes interrupted, and the steer drains.
func (d *Dispatcher) adoptSteerStopLocked(s *runState, key string) *Turn {
	var riding *Turn
	for i := range s.record.Turns {
		t := &s.record.Turns[i]
		if t.Steer && t.Outcome == "" && t.SteerFate == steerDrained && !t.isBound() {
			d.bindKeyLocked(s, t.TurnID, key)
			return t
		}
		if riding == nil && t.ridingSteer() {
			riding = t
		}
	}
	if riding == nil {
		return nil
	}
	id, into := riding.TurnID, riding.SteeredInto
	// Drained before the turn it steered closes, so that close does not
	// take it for orphaned.
	d.markDrainedLocked(s, riding)
	if turnByID(s.record, into).Outcome == "" {
		d.closeTurnLocked(s, into, TurnInterrupted, fmt.Sprintf("interrupted: the steer sent into this turn (%s) ran as the next turn", id))
	}
	d.drainSteersLocked(s, []string{id})
	d.bindKeyLocked(s, id, key)
	return &s.record.Turns[turnIndexByID(s.record.Turns, id)]
}

// drainedSteerOfClosedKeyLocked is the drained steer a shell-hook Stop under
// key, the closed id of the turn it steered, can only be: claude ran it next
// under that turn's id.
func drainedSteerOfClosedKeyLocked(s *runState, key string) *Turn {
	if isBridgeKey(key) {
		return nil
	}
	for i := range s.record.Turns {
		t := &s.record.Turns[i]
		if !t.Steer || t.Outcome != "" || t.SteerFate != steerDrained || t.isBound() {
			continue
		}
		if into := turnIndexByID(s.record.Turns, t.SteeredInto); into >= 0 && s.record.Turns[into].hasKey(key) {
			return t
		}
	}
	return nil
}

// steerInterruptedText is the result of a steer whose turn was interrupted
// before the steer entered it.
const steerInterruptedText = "the turn this steer was sent into was interrupted before the steer entered it"

func (d *Dispatcher) interruptRidingSteersLocked(s *runState, into []string) {
	for i := range s.record.Turns {
		if t := s.record.Turns[i]; t.ridingSteer() && slices.Contains(into, t.SteeredInto) {
			d.closeTurnLocked(s, t.TurnID, TurnInterrupted, steerInterruptedText)
		}
	}
}

// unclaimedSteer reports a delivered steer no harness turn has claimed yet:
// riding, or drained with its turn not yet started.
func unclaimedSteer(t Turn) bool {
	return t.Steer && t.Outcome == "" && t.Delivered && !t.isBound() && t.SteerFate != steerFolded
}

// claimSteerByTextLocked claims, for a bridged turn.start without a stamp,
// the run's open steer whose text it began with: leo's paste, which the mod
// sees as composer input. It is no person's turn.
func (d *Dispatcher) claimSteerByTextLocked(s *runState, prompt, hid string) *Turn {
	want := normalizePrompt(prompt)
	if want == "" {
		return nil
	}
	for i := range s.record.Turns {
		t := &s.record.Turns[i]
		if t.Steer && t.Outcome == "" && !t.isBound() && t.SteerFate != steerFolded && normalizePrompt(t.Text) == want {
			return d.deliverTurnLocked(s, t.TurnID, hid)
		}
	}
	return nil
}

// bridgeSteerFoldsLocked reads which steers riding a turn a bridged
// turn.complete folded in (folded_command_ids): each riding steer is folded
// if the mod listed its command, else drained.
func bridgeSteerFoldsLocked(s *runState, p map[string]any) steerFolds {
	listed, _ := p["folded_command_ids"].([]any)
	folds := steerFolds{}
	for _, t := range s.record.Turns {
		// Unseen ones too: a turn.complete can beat the steer's ack.
		if !t.Steer || t.Outcome != "" || t.SteerFate != "" || t.commandID == "" {
			continue
		}
		folds[t.TurnID] = slices.ContainsFunc(listed, func(v any) bool { id, _ := v.(string); return id != "" && id == t.commandID })
	}
	return folds
}

// dropSteerLocked resolves the steer the mod says dropped (its submit
// resolved {drop} or rejected after its ack) interrupted, with the reason.
// A steer already resolved, or running as its own turn, is left alone.
func (d *Dispatcher) dropSteerLocked(s *runState, commandID, reason string) {
	if commandID == "" {
		return
	}
	for i := range s.record.Turns {
		t := s.record.Turns[i]
		if !t.Steer || t.commandID != commandID || t.Outcome != "" || t.isBound() {
			continue
		}
		if reason == "" {
			reason = "the steer was dropped before it ran"
		}
		d.closeTurnLocked(s, t.TurnID, TurnInterrupted, reason)
		return
	}
}

// loseOpenSteersLocked resolves an adopted run's steers that were not yet a
// turn of their own (unseen or riding) lost: what would have placed them
// (the arming, the bridge command id) lived only in the dead daemon. They
// may or may not have run. A drained steer is a working turn and stays.
func (d *Dispatcher) loseOpenSteersLocked(s *runState) {
	for _, t := range s.record.Turns {
		if t.openSteerOutside() {
			d.closeTurnLocked(s, t.TurnID, TurnLost, endedSteerText(t.Text, "the daemon restarted"))
		}
	}
	s.pendingSteer = ""
}

// markDrainedLocked records that the session runs steer t as a turn of its
// own. Running a whole turn, it holds a slot as any turn does: the one the
// turn it steered held, else one adopted, since it already runs.
func (d *Dispatcher) markDrainedLocked(s *runState, t *Turn) {
	t.SteerFate = steerDrained
	d.moveSlotToSteerLocked(s, t)
	if !t.SlotHeld {
		d.slotsFor(s).Adopt()
		t.SlotHeld = true
	}
}

// moveSlotToSteerLocked hands steer t the slot of the turn it steered, if
// that turn still holds one. The slot changes owner without being freed, so
// no queued start can take it in between.
func (d *Dispatcher) moveSlotToSteerLocked(s *runState, t *Turn) {
	if t.SlotHeld {
		return
	}
	i := turnIndexByID(s.record.Turns, t.SteeredInto)
	if i < 0 || !s.record.Turns[i].SlotHeld {
		return
	}
	s.record.Turns[i].SlotHeld = false
	t.SlotHeld = true
}
