package codex

import (
	"fmt"
	"slices"
	"strings"
)

// MinAppServerVersion is the oldest codex whose app-server leo will use.
const MinAppServerVersion = "0.180.0"

// approveForMe is what --approve-for-me stands for, as server settings (checked
// against codex 0.180.0). There they hold for every thread, while on a TUI of
// its own the flag covers the first conversation, and one after /new or /clear
// takes any defaults config.toml sets. That difference is accepted.
var approveForMe = []string{
	"-c", `sandbox_mode="workspace-write"`,
	"-c", `approval_policy="on-request"`,
	"-c", `approvals_reviewer="auto_review"`,
}

const approveForMeFlag = "--approve-for-me"

// SplitArgs divides an interactive argv from Args into what the app-server
// takes and what stays on the TUI attached to it. Settings go on the server,
// as -c overrides: on a --remote TUI, MCP overrides are silently ignored and
// permission flags fail on resume. Only the leading resume/fork stays with the
// TUI.
//
// Any argument not listed here is an error, as is --approve-for-me with a flag
// codex refuses next to it, and the launch should run without an app-server. The
// error names the flag, never a value: -c overrides can carry secrets.
func SplitArgs(args []string) (server, tui []string, err error) {
	start := 0
	if len(args) > 0 && (args[0] == "resume" || args[0] == "fork") {
		if len(args) < 2 || strings.HasPrefix(args[1], "-") {
			return nil, nil, fmt.Errorf("codex: %s without a session id", args[0])
		}
		tui = []string{args[0], args[1]}
		start = 2
	}
	var permissionFlags []string
	for i := start; i < len(args); i++ {
		flag := args[i]
		if slices.Contains([]string{approveForMeFlag, "-a", "--sandbox"}, flag) {
			permissionFlags = append(permissionFlags, flag)
		}
		if flag == approveForMeFlag {
			continue
		}
		key, isSetting := serverSettings[flag]
		if !isSetting && flag != "-c" {
			return nil, nil, fmt.Errorf("codex: app-server mode does not know %s", argName(flag, i))
		}
		if i+1 >= len(args) {
			return nil, nil, fmt.Errorf("codex: %s without a value", flag)
		}
		i++
		value := args[i]
		if isSetting {
			value = key + "=" + tomlString(value)
		}
		server = append(server, "-c", value)
	}
	if !slices.Contains(permissionFlags, approveForMeFlag) {
		return server, tui, nil
	}
	if len(permissionFlags) > 1 {
		return nil, nil, fmt.Errorf("codex: %s cannot be used together", strings.Join(permissionFlags, " and "))
	}
	// Last, because codex keeps the last value of a key and itself applies the
	// preset after every -c.
	return append(server, approveForMe...), tui, nil
}

// AskedModel is the model an interactive argv from Args asks for, empty when it
// leaves codex's choice alone.
func AskedModel(args []string) string {
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--model":
			return args[i+1]
		case "-c":
			i++ // a value, which may look like anything
		}
	}
	return ""
}

// Permissions is what an interactive argv from Args asks codex for, in
// config.toml's words. "" is a setting it leaves to codex.
type Permissions struct{ Approval, Sandbox, Reviewer string }

// AskedPermissions reads args as SplitArgs gives them to the app-server. It is
// zero for an argv SplitArgs refuses.
func AskedPermissions(args []string) Permissions {
	server, _, err := SplitArgs(args)
	if err != nil {
		return Permissions{}
	}
	var asked Permissions
	for _, arg := range server {
		key, value, _ := strings.Cut(arg, "=")
		switch key {
		case "approval_policy":
			asked.Approval = strings.Trim(value, `"`)
		case "sandbox_mode":
			asked.Sandbox = strings.Trim(value, `"`)
		case "approvals_reviewer":
			asked.Reviewer = strings.Trim(value, `"`)
		}
	}
	return asked
}

// serverSettings maps the flags that become a config key on the server.
var serverSettings = map[string]string{
	"-a":        "approval_policy",
	"--sandbox": "sandbox_mode",
	"--model":   "model",
}

// argName identifies an argument without repeating anything that could be a
// value: a flag's name, or a positional's place.
func argName(arg string, index int) string {
	switch {
	case strings.HasPrefix(arg, "--"):
		name, _, _ := strings.Cut(arg, "=")
		return name
	case strings.HasPrefix(arg, "-") && len(arg) >= 2:
		return arg[:2]
	default:
		return fmt.Sprintf("the positional argument at %d", index)
	}
}
