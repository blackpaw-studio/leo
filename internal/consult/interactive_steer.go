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
// runtime has committed to it. A runtime without it cannot steer.
type steeringRuntime interface {
	Steer(ctx context.Context, paneID, text string, arm func() error) error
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
	err := rt.Steer(withCommandID(ctx, commandID), pane, message, func() error {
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
	if err != nil {
		if d.daemonCtx.Err() != nil {
			// The daemon shut down while the steer was in the pane's hands:
			// it may have landed, so it is lost, not rejected.
			d.closeTurnLocked(s, turnID, TurnLost, endedSteerText(message, "the daemon shut down"))
		} else {
			d.closeTurnLocked(s, turnID, TurnRejected, err.Error())
		}
		return result, err
	}
	result.Delivered = turnByID(s.record, turnID).Delivered
	return result, nil
}
