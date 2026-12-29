package codex

import (
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/harness"
)

// argvMatrix is every interactive launch shape Codex.Args can be asked for:
// each permission mode, with and without every optional spec field.
func argvMatrix(t *testing.T) []harness.LaunchSpec {
	t.Helper()
	modes := []string{""}
	for mode := range validPermissionModes {
		modes = append(modes, mode)
	}
	full := &LeoMCPBridge{Command: "/bin/leo", Args: []string{"mcp-server"}, EnvVars: []string{"LEO_PROCESS_NAME"},
		ApprovalMode: "approve", ToolTimeout: time.Minute}
	var specs []harness.LaunchSpec
	for _, mode := range modes {
		bare := harness.LaunchSpec{Kind: harness.KindAgent, Options: Options{PermissionMode: mode}}
		rich := harness.LaunchSpec{
			Kind: harness.KindAgent, Name: "a", Model: "gpt-5.6-sol", Effort: "high",
			Workspace: t.TempDir(), SystemContext: "be \"kind\"\nalways",
			Options: Options{PermissionMode: mode, LeoMCP: full},
		}
		dispatched := rich
		dispatched.Dispatched = true
		readOnly := rich
		readOnly.ReadOnly = &harness.ReadOnlySandbox{}
		specs = append(specs, bare, rich, dispatched, readOnly)
	}
	return specs
}
