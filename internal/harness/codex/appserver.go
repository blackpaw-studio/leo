package codex

import (
	"fmt"
	"strings"
)

// MinAppServerVersion is the oldest codex whose app-server leo will use.
const MinAppServerVersion = "0.180.0"

// SplitArgs divides an interactive argv from Args into what the app-server
// takes and what stays on the TUI attached to it. Settings go on the server,
// as -c overrides: on a --remote TUI, MCP overrides are silently ignored and
// permission flags fail on resume. Only the leading resume/fork stays with the
// TUI.
//
// Any other argument is an error, and the launch should run without an
// app-server. The error names the flag, never a value: -c overrides can carry
// secrets.
func SplitArgs(args []string) (server, tui []string, err error) {
	start := 0
	if len(args) > 0 && (args[0] == "resume" || args[0] == "fork") {
		if len(args) < 2 || strings.HasPrefix(args[1], "-") {
			return nil, nil, fmt.Errorf("codex: %s without a session id", args[0])
		}
		tui = []string{args[0], args[1]}
		start = 2
	}
	for i := start; i < len(args); i++ {
		flag := args[i]
		if flag == "--approve-for-me" {
			server = append(server,
				"-c", "sandbox_mode="+tomlString("workspace-write"),
				"-c", "approval_policy="+tomlString("on-request"),
				"-c", "approvals_reviewer="+tomlString("auto_review"))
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
	return server, tui, nil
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
