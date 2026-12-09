package bridge

import (
	"context"
	"errors"
	"testing"
)

// A timed-out command says whether the hub had written it to a stream: one
// written may still run in the mod, one never written cannot.
func TestAbandonReportsWhetherWritten(t *testing.T) {
	t.Run("written", func(t *testing.T) {
		clock := newFakeClock()
		h := newTestHub(clock)
		s := mustConnect(t, h, agentA)
		done := sendAsync(context.Background(), h, agentA, Steer("also say BANANA"))
		_ = mustNext(t, s)
		clock.waitArmed(t)
		clock.Advance(DefaultAckTimeout)
		err := result(t, done)
		if !errors.Is(err, ErrAckTimeout) || !errors.Is(err, ErrWritten) {
			t.Fatalf("Send err = %v, want ErrAckTimeout and ErrWritten", err)
		}
	})
	t.Run("never written", func(t *testing.T) {
		clock := newFakeClock()
		h := newTestHub(clock)
		_ = mustConnect(t, h, agentA) // connected, but the stream never reads
		done := sendAsync(context.Background(), h, agentA, Steer("also say BANANA"))
		clock.waitArmed(t)
		clock.Advance(DefaultAckTimeout)
		err := result(t, done)
		if !errors.Is(err, ErrAckTimeout) || errors.Is(err, ErrWritten) {
			t.Fatalf("Send err = %v; a command no stream took was reported written", err)
		}
	})
}
