// Package pi adapts leo's harness-neutral LaunchSpec to the pi coding agent
// CLI (@earendil-works/pi-coding-agent). Scheduled tasks run one-shot
// (pi -p --mode json); ephemeral agents, persistent sessions and interactive
// dispatches drive the pi TUI in a leo tmux session through the shared
// tmuxtui driver. Leo's MCP server reaches pi through a per-launch overlay
// agent dir (see overlay.go); turn boundaries come from a leo extension
// (see extension/leo-turns.ts).
package pi

import (
	"fmt"

	"github.com/blackpaw-studio/leo/internal/harness"
)

// Pi is the pi coding agent adapter.
type Pi struct{}

func init() { harness.Register(Pi{}) }

func (Pi) Name() string   { return "pi" }
func (Pi) Binary() string { return "pi" }

// ValidateModel is a format check only: pi resolves provider/id (and bare
// ids) against its own catalog and models.json, and reports unknown ones.
func (Pi) ValidateModel(model string) error {
	return harness.ValidateModelFormat(model)
}

// ValidateEffort accepts pi's --thinking levels.
func (Pi) ValidateEffort(effort string) error {
	switch effort {
	case "", "off", "minimal", "low", "medium", "high", "xhigh", "max":
		return nil
	default:
		return fmt.Errorf("%q is not valid (use off, minimal, low, medium, high, xhigh, or max)", effort)
	}
}

// SupportsChannels: pi has no channel plugins; it messages via leo's MCP
// tools.
func (Pi) SupportsChannels() bool { return false }

// SupportsKind: scheduled tasks run one-shot; agents, persistent sessions
// and dispatches drive the pi TUI in tmux.
func (Pi) SupportsKind(k harness.Kind) bool {
	return k == harness.KindTask || k == harness.KindAgent
}
