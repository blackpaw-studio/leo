package pi

import (
	"fmt"
	"sort"

	"github.com/blackpaw-studio/leo/internal/harness"
)

// Options carries the pi-specific launch settings. pi takes no
// harness_options today; every field is runtime-only, filled by the caller.
type Options struct {
	// Identity keys the launch's overlay agent dir (see launchIdentity).
	Identity string
	// LeoMCP is leo's MCP server, added to the overlay mcp.json; nil = none.
	LeoMCP *LeoMCPBridge
}

// DecodeOptions strictly decodes harness_options: pi accepts no keys, so any
// key is an error. Keys are checked in sorted order for deterministic errors.
func (Pi) DecodeOptions(raw map[string]any) (any, error) {
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) > 0 {
		return nil, fmt.Errorf("unknown option %q (pi takes no harness_options)", keys[0])
	}
	return Options{}, nil
}

// OptionsSchema: pi has no harness_options.
func (Pi) OptionsSchema() []harness.OptionField { return nil }
