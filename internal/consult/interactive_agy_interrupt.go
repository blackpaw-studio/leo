package consult

import (
	"fmt"
	"os"

	"github.com/blackpaw-studio/leo/internal/tmux"
)

// agy (1.5.20) fires no Stop hook when Escape cuts a turn short in its TUI,
// so an interrupted dispatch turn would stay open and hold its slot. The
// sweep reads the interruption off the pane instead and closes the turn the
// way an Interrupt report would.

const agyHarness = "antigravity"

// agyInterruptedText is the result of a turn closed from agy's screen.
const agyInterruptedText = "agy turn interrupted in its pane (Escape); agy reports no result for it"

// paneSnapshotRuntime captures a pane's screen.
type paneSnapshotRuntime interface {
	PaneSnapshot(pane string) (screen string, empty bool, err error)
}

// agyWorkingTurnLocked is the turn the sweep should check agy's screen for:
// the working turn of a running agy run, or "".
func agyWorkingTurnLocked(s *runState) string {
	if s.record.Harness != agyHarness || s.record.Status != StatusRunning {
		return ""
	}
	if t := lastWorkingTurnLocked(s); t != nil {
		return t.TurnID
	}
	return ""
}

// agyPaneInterrupted reports whether pane shows agy's interrupted screen.
func agyPaneInterrupted(rt InteractiveRuntime, pane string) bool {
	snap, ok := rt.(paneSnapshotRuntime)
	if !ok {
		return false
	}
	screen, _, err := snap.PaneSnapshot(pane)
	return err == nil && tmux.AntigravityTurnInterrupted(screen)
}

// closeAgyInterruptedLocked closes turnID as interrupted when it is still
// the run's working turn, and marks the run so a Stop agy sends late for it
// cannot close the next turn (see dropLateAgyStopLocked).
func (d *Dispatcher) closeAgyInterruptedLocked(s *runState, turnID string) {
	if agyWorkingTurnLocked(s) != turnID {
		return
	}
	d.stopUnkeyedLocked(s, "interrupt", map[string]any{"hook_event_name": "Interrupt"}, TurnInterrupted, agyInterruptedText, "", nil)
	s.agyInterrupted = true
}

// dropLateAgyStopLocked swallows a Stop or Interrupt that arrives after the
// sweep closed its turn from the screen and before agy submitted anything
// new: it belongs to the closed turn, and would otherwise close a follow-up
// still waiting to submit.
func (d *Dispatcher) dropLateAgyStopLocked(s *runState, event string) bool {
	if !s.agyInterrupted || hasWorkingTurnLocked(s) {
		return false
	}
	s.agyInterrupted = false
	fmt.Fprintf(os.Stderr, "dispatch %s: dropping a late %s for the turn closed as interrupted from its pane\n", s.record.ID, event)
	return true
}
