// Package antigravity adapts leo's harness-neutral LaunchSpec to Google's
// Antigravity CLI (agy). Scheduled tasks run one-shot (agy -p --output-format
// json); ephemeral agents and persistent sessions drive the agy TUI in a leo
// tmux session through the shared tmuxtui driver. Hooks and leo's MCP server
// reach agy through a leo-managed agy plugin (see plugin.go), because agy
// loads hooks and MCP servers only from global config or plugins.
package antigravity

import (
	"fmt"

	"github.com/blackpaw-studio/leo/internal/harness"
)

// Antigravity is the Google Antigravity CLI adapter.
type Antigravity struct{}

func init() { harness.Register(Antigravity{}) }

func (Antigravity) Name() string   { return "antigravity" }
func (Antigravity) Binary() string { return "agy" }

// ValidateModel is a format check only: model slugs come from `agy models`,
// which needs sign-in, and agy reports unknown ones itself.
func (Antigravity) ValidateModel(model string) error {
	return harness.ValidateModelFormat(model)
}

func (Antigravity) ValidateEffort(effort string) error {
	switch effort {
	case "", "low", "medium", "high", "xhigh", "max":
		return nil
	default:
		return fmt.Errorf("%q is not valid (use low, medium, high, xhigh, or max)", effort)
	}
}

func (Antigravity) SupportsChannels() bool { return false }

// SupportsKind: scheduled tasks run one-shot; agents and persistent sessions
// drive the agy TUI in tmux.
func (Antigravity) SupportsKind(k harness.Kind) bool {
	return k == harness.KindTask || k == harness.KindAgent
}
