package mcp

import "testing"

// The table mirrors scripts/harness-probe results: honoring clients get
// client tools as native MCP tools, the rest the fixed fallback.
func TestHonorsToolListChanged(t *testing.T) {
	for client, want := range map[string]bool{
		"claude-code":      true,
		"opencode":         true,
		"pi":               true, // pi 1.7.0 re-lists and calls a late tool (probed 2026-11-29)
		"codex-mcp-client": false,
		"":                 false,
		"something-else":   false,
	} {
		if got := honorsToolListChanged(client); got != want {
			t.Errorf("honorsToolListChanged(%q) = %v, want %v", client, got, want)
		}
	}
}
