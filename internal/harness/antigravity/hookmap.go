package antigravity

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

// hookInput is the subset of agy's hook stdin leo reads (camelCase protojson;
// fixtures in testdata/hooks).
type hookInput struct {
	Event             string `json:"hookEventName"`
	ConversationID    string `json:"conversationId"`
	TranscriptPath    string `json:"transcriptPath"`
	Cwd               string `json:"cwd"`
	LastUserInput     string `json:"lastUserInput"`
	InvocationNum     *int   `json:"invocationNum"`
	TerminationReason string `json:"terminationReason"`
	Error             string `json:"error"`
	FullyIdle         *bool  `json:"fullyIdle"`
	ToolCall          *struct {
		Name string         `json:"name"`
		Args map[string]any `json:"args"`
	} `json:"toolCall"`
}

// terminationUserCanceled is agy's Stop reason for a user abort. agy 1.5.20
// fires no Stop at all for an Escape in the TUI, so this rarely arrives.
const terminationUserCanceled = "USER_CANCELED"

// ParseHookInput decodes agy hook stdin.
func ParseHookInput(stdin []byte) (hookInput, error) {
	var in hookInput
	if err := json.Unmarshal(stdin, &in); err != nil {
		return hookInput{}, fmt.Errorf("antigravity: hook payload: %w", err)
	}
	return in, nil
}

// Translate maps one agy hook payload to the Claude-shaped report leo's
// daemon consumes (hook_event_name, session_id, prompt,
// last_assistant_message, …). ok=false means the event carries nothing for
// leo: a PreInvocation after the first of its turn (agy fires one per model
// call), a Stop while background work still runs, or an event leo ignores.
func Translate(stdin []byte) (map[string]any, bool, error) {
	in, err := ParseHookInput(stdin)
	if err != nil {
		return nil, false, err
	}
	if in.ConversationID == "" {
		return nil, false, errors.New("antigravity: hook payload has no conversationId")
	}
	report := func(event string) map[string]any {
		r := map[string]any{"hook_event_name": event, "session_id": in.ConversationID, "cwd": in.Cwd}
		if in.TranscriptPath != "" {
			r["transcript_path"] = in.TranscriptPath
		}
		return r
	}
	switch in.Event {
	case eventSessionStart:
		return report("SessionStart"), true, nil
	case eventPreInvocation:
		if in.InvocationNum == nil || *in.InvocationNum != 0 {
			return nil, false, nil
		}
		r := report("UserPromptSubmit")
		r["prompt"] = in.LastUserInput
		return r, true, nil
	case eventStop:
		return translateStop(in, report)
	}
	return nil, false, nil
}

func translateStop(in hookInput, report func(string) map[string]any) (map[string]any, bool, error) {
	if in.FullyIdle != nil && !*in.FullyIdle {
		return nil, false, nil
	}
	if in.TerminationReason == terminationUserCanceled {
		return report("Interrupt"), true, nil
	}
	// An errored turn closes as a Stop carrying the error: leo's dispatch
	// turn tracking has no StopFailure, and a turn left open would read as
	// still working. Dispatch delivers only last_assistant_message, so the
	// failure leads it; any partial reply follows.
	r := report("Stop")
	text := lastAssistantText(in.TranscriptPath)
	if in.Error != "" {
		r["error"] = in.Error
		failure := "agy turn failed: " + in.Error
		if text == "" {
			text = failure
		} else {
			text = failure + "\n\n" + text
		}
	}
	r["last_assistant_message"] = text
	return r, true, nil
}

// lastAssistantText is the final turn's reply: the content of the last
// PLANNER_RESPONSE after the last USER_INPUT in agy's transcript, "" when the
// turn has none or the transcript is unreadable. agy's Stop payload carries
// no assistant text of its own.
func lastAssistantText(path string) string {
	if path == "" {
		return ""
	}
	f, err := os.Open(path) // #nosec G304 -- path is agy's own transcript, from its hook payload
	if err != nil {
		return ""
	}
	defer f.Close()
	r := bufio.NewReader(f)
	text := ""
	for {
		line, err := r.ReadBytes('\n')
		if s, ok := parseStep(bytes.TrimSpace(line)); ok {
			switch s.Type {
			case stepUserInput:
				text = ""
			case stepPlannerResponse:
				if s.Content != "" {
					text = s.Content
				}
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				return ""
			}
			return text
		}
	}
}

func parseStep(line []byte) (transcriptStep, bool) {
	var s transcriptStep
	if len(line) == 0 || json.Unmarshal(line, &s) != nil {
		return transcriptStep{}, false
	}
	return s, true
}

// ToolPolicy is what the PreToolUse hook enforces for a leo launch.
type ToolPolicy struct {
	ReadOnly    bool // deny shell, writes and delegation (LEO_READONLY=1)
	NoSubagents bool // deny agy's own subagent tools in a dispatch
	StripTmux   bool // keep the leo tmux server out of shell commands
}

var subagentTools = map[string]bool{"invoke_subagent": true, "define_subagent": true, "manage_subagents": true, "swarm": true, "run_workflow": true}

// A read-only session denies every tool except these. agy routes every MCP
// call through call_mcp_tool, so leo's own read-only MCP tools are allowed by
// server and tool name; any other server, and every tool agy adds later, is
// denied.
const mcpCallTool = "call_mcp_tool"

var (
	readOnlyNativeTools = map[string]bool{"read_file": true}
	// leoMCPServers are the names agy accepts for the leo plugin's server:
	// bare, or namespaced by the plugin (verified with agy 1.5.20).
	leoMCPServers       = map[string]bool{pluginName: true, pluginName + "_" + pluginName: true}
	readOnlyLeoMCPTools = map[string]bool{
		"leo_skill": true, "leo_list_agents": true, "leo_list_tasks": true, "leo_list_templates": true,
		"leo_delegation": true, "leo_wait": true, "leo_dispatch_output": true,
		"leo_chat_history": true, "leo_chat_schedule_list": true,
	}
)

// askReply leaves the call to agy's own permission flow. Never answer {}:
// agy treats a PreToolUse reply without a decision as a deny (verified
// 2026-11-29).
var askReply = []byte(`{"decision":"ask"}`)

// PassThroughReply is the hook stdout that changes nothing for event.
func PassThroughReply(event string) []byte {
	if event == eventPreToolUse {
		return append([]byte(nil), askReply...)
	}
	return []byte(`{}`)
}

// PreToolUseReply decides one tool call. The plugin's matcher sends every
// tool here.
func PreToolUseReply(stdin []byte, p ToolPolicy) []byte {
	in, err := ParseHookInput(stdin)
	if err != nil || in.ToolCall == nil {
		if p.ReadOnly {
			return deny("leo: unreadable tool call in a read-only session")
		}
		return append([]byte(nil), askReply...)
	}
	if p.ReadOnly {
		if reason := readOnlyRefusal(in.ToolCall.Name, in.ToolCall.Args); reason != "" {
			return deny("leo: this is a read-only session; " + reason + " is not allowed")
		}
	}
	name := in.ToolCall.Name
	switch {
	case p.NoSubagents && subagentTools[name]:
		return deny("leo: dispatched sessions cannot start subagents; use leo_dispatch")
	case p.StripTmux && name == "run_command":
		if cmd, ok := in.ToolCall.Args["CommandLine"].(string); ok {
			return mustJSON(map[string]any{"decision": "ask", "overwrite": map[string]any{"CommandLine": "unset TMUX TMUX_PANE\n" + cmd}})
		}
	}
	return append([]byte(nil), askReply...)
}

// readOnlyRefusal names what a read-only session refuses in this call, or
// returns "" when the call is on the allowlist.
func readOnlyRefusal(name string, args map[string]any) string {
	if readOnlyNativeTools[name] {
		return ""
	}
	if name != mcpCallTool {
		return name
	}
	server, _ := args["ServerName"].(string)
	if !leoMCPServers[server] {
		return "MCP server " + server
	}
	tool, _ := args["ToolName"].(string)
	if !readOnlyLeoMCPTools[tool] {
		return "leo MCP tool " + tool
	}
	return ""
}

func deny(reason string) []byte {
	return mustJSON(struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}{"deny", reason})
}

func mustJSON(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return append([]byte(nil), askReply...) // unreachable for leo's own values
	}
	return bytes.TrimRight(buf.Bytes(), "\n")
}
