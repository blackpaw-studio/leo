//go:build e2e

package e2e

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/consult"
)

// steerTurnDelay keeps the fake claude's opening turn running long enough
// for the steer to land in it.
const steerTurnDelay = 8 * time.Second

// TestInteractiveDispatchSteerChangesOutput: a send to a running claude
// dispatch steers its turn instead of being refused. The claude-shaped fake
// TUI queues it as claude does and answers it in the running turn's one
// Stop, so the steer resolves with that turn's result and changes it.
func TestInteractiveDispatchSteerChangesOutput(t *testing.T) {
	s := newInteractiveE2EWithOptions(t, interactiveOptions{
		extraConfig: func(ws string) string {
			home := mkTempE2EDir(t, "leo-e2e-steer-home-*")
			return fmt.Sprintf("  steerclaude:\n    harness: claude\n    model: sonnet\n    workspace: %s\n    env:\n      HOME: %s\n      FAKECLAUDE_TUI: claude\n      FAKECLAUDE_REPLY_DELAY_MS: \"%d\"\n", ws, home, steerTurnDelay.Milliseconds())
		},
	})
	var started consult.Started
	s.request(t, http.MethodPost, "/api/dispatch", map[string]any{"template": "steerclaude", "prompt": "count the lines", "cwd": s.ws, "mode": "interactive", "release_on_finish": false}, &started)
	s.waitFor(t, func() bool {
		rec := s.record(t, started.ID)
		return rec.Status == consult.StatusRunning && len(rec.Turns) == 1 && rec.Turns[0].Delivered
	})

	const steer = "STEER-E2E also say BANANA"
	sent := s.send(t, started.ID, steer)
	if sent.TurnID != started.ID+"#2" || sent.SteeredInto != started.ID+"#1" {
		t.Fatalf("send = %+v, want its own turn #2 steered into #1", sent)
	}

	got := s.waitTurn(t, sent.TurnID, 2*steerTurnDelay+30*time.Second)
	if got.Outcome != consult.TurnFinished || !strings.Contains(got.Text, "STEER: "+steer) {
		t.Fatalf("steer turn = %+v, want it finished with the steered turn's answer", got)
	}
	first := s.wait(t, started.ID+"#1")
	if first.Outcome != consult.TurnFinished || first.Text != got.Text {
		t.Fatalf("turn #1 = %+v, want the same answer the steer resolved with (%q)", first, got.Text)
	}
	rec := s.record(t, started.ID)
	if len(rec.Turns) != 2 || !rec.Turns[1].Steer || rec.Turns[1].SteeredInto != started.ID+"#1" || rec.Turns[1].SteerFate != "folded" {
		t.Fatalf("turns = %+v, want #2 a folded steer into #1", rec.Turns)
	}
	if rec.Steered {
		t.Fatal("a steer marked the record steered: it is leo's send, not human typing")
	}
	s.cancel(t, started.ID)
}
