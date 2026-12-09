package consult

import (
	"context"
	"errors"
	"fmt"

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
	case d.daemonCtx.Err() != nil:
		// The daemon shut down while the steer was in the pane's hands:
		// it may have landed, so it is lost, not rejected.
		d.closeTurnLocked(s, turnID, TurnLost, endedSteerText(message, "the daemon shut down"))
		return result, err
	default:
		d.closeTurnLocked(s, turnID, TurnRejected, err.Error())
		return result, err
	}
	if acked && turnByID(s.record, turnID).Outcome == "" {
		// The runtime saw the steer taken: it rides the turn it steered.
		if t := d.deliverTurnLocked(s, turnID, ""); t != nil {
			d.persistTurnLocked(s, *t)
		}
	}
	result.Delivered = turnByID(s.record, turnID).Delivered
	return result, nil
}
