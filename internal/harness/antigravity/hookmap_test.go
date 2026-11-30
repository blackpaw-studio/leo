package antigravity

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// fixtureWithTranscript loads a hook fixture and points its transcriptPath at
// a copy of the named transcript fixture (or a missing file when "").
func fixtureWithTranscript(t *testing.T, hook, transcript string) []byte {
	t.Helper()
	var p map[string]any
	if err := json.Unmarshal(readFixture(t, "hooks/"+hook), &p); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "transcript_full.jsonl")
	if transcript != "" {
		if err := os.WriteFile(path, readFixture(t, transcript), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	p["transcriptPath"] = path
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTranslateHookEvents(t *testing.T) {
	const cid = "cba03a9c-072f-4dbe-ab56-2f610a22af01"
	tests := []struct {
		name    string
		stdin   []byte
		want    map[string]any // nil = dropped
		wantKey []string       // keys whose values are checked; transcript_path is per-test
	}{
		{
			name:  "SessionStart reports the conversation id",
			stdin: readFixture(t, "hooks/session_start.json"),
			want:  map[string]any{"hook_event_name": "SessionStart", "session_id": cid, "cwd": "/tmp/agyfix/nogit.Q35x"},
		},
		{
			name:  "first PreInvocation is the user's prompt",
			stdin: readFixture(t, "hooks/pre_invocation_first.json"),
			want: map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "31c3b5da-6552-473a-993b-7f044d02ee3f",
				"prompt": "first prompt", "cwd": "/tmp/agyfix/nogit.CBg5"},
		},
		{
			name:  "later PreInvocation in the same turn is dropped",
			stdin: readFixture(t, "hooks/pre_invocation.json"),
		},
		{
			name:  "PostInvocation is dropped",
			stdin: readFixture(t, "hooks/post_invocation.json"),
		},
		{
			name:  "idle Stop carries the turn's final text from the transcript",
			stdin: fixtureWithTranscript(t, "stop.json", "transcript.jsonl"),
			want: map[string]any{"hook_event_name": "Stop", "session_id": cid, "cwd": "/tmp/agyfix/nogit.Q35x",
				"last_assistant_message": "DONE-AFTER-TOOL"},
		},
		{
			name:  "Stop without a readable transcript still closes the turn",
			stdin: fixtureWithTranscript(t, "stop.json", ""),
			want:  map[string]any{"hook_event_name": "Stop", "session_id": cid, "cwd": "/tmp/agyfix/nogit.Q35x", "last_assistant_message": ""},
		},
		{
			name:  "error Stop closes the turn with the error",
			stdin: fixtureWithTranscript(t, "stop_error.json", ""),
			want: map[string]any{"hook_event_name": "Stop", "session_id": "c5a3fc41-d6c1-435b-87b5-1bef1bb1ba05", "cwd": "/tmp/agyfix/nogit.pzSC",
				"last_assistant_message": "agy turn failed: generating and executing: Error 500, Message: fake internal error, Status: INTERNAL, Details: []",
				"error":                  "generating and executing: Error 500, Message: fake internal error, Status: INTERNAL, Details: []"},
		},
		{
			// A reply the model wrote before failing must not make the
			// failed turn read as a success.
			name:  "error Stop after partial output still leads with the failure",
			stdin: fixtureWithTranscript(t, "stop_error.json", "transcript.jsonl"),
			want: map[string]any{"hook_event_name": "Stop", "session_id": "c5a3fc41-d6c1-435b-87b5-1bef1bb1ba05", "cwd": "/tmp/agyfix/nogit.pzSC",
				"last_assistant_message": "agy turn failed: generating and executing: Error 500, Message: fake internal error, Status: INTERNAL, Details: []\n\nDONE-AFTER-TOOL",
				"error":                  "generating and executing: Error 500, Message: fake internal error, Status: INTERNAL, Details: []"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok, err := Translate(tt.stdin)
			if err != nil {
				t.Fatal(err)
			}
			if tt.want == nil {
				if ok {
					t.Fatalf("want dropped, got %v", got)
				}
				return
			}
			if !ok {
				t.Fatal("dropped, want a report")
			}
			delete(got, "transcript_path")
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got  %v\nwant %v", got, tt.want)
			}
		})
	}
}

func TestTranslateStopVariants(t *testing.T) {
	base := func(mut func(map[string]any)) []byte {
		var p map[string]any
		if err := json.Unmarshal(fixtureWithTranscript(t, "stop.json", "transcript.jsonl"), &p); err != nil {
			t.Fatal(err)
		}
		mut(p)
		b, _ := json.Marshal(p)
		return b
	}
	if _, ok, _ := Translate(base(func(p map[string]any) { p["fullyIdle"] = false })); ok {
		t.Error("Stop with background work still running must be dropped")
	}
	got, ok, err := Translate(base(func(p map[string]any) { p["terminationReason"] = "USER_CANCELED" }))
	if err != nil || !ok || got["hook_event_name"] != "Interrupt" {
		t.Errorf("USER_CANCELED = %v, %v, %v; want Interrupt", got, ok, err)
	}
}

func TestTranslateRejectsBadPayload(t *testing.T) {
	if _, _, err := Translate([]byte("not json")); err == nil {
		t.Error("want error for non-JSON stdin")
	}
	if _, ok, err := Translate([]byte(`{"hookEventName":"SessionStart"}`)); ok || err == nil {
		t.Errorf("missing conversationId: ok=%v err=%v", ok, err)
	}
}

func TestLastAssistantTextTakesTheFinalTurnOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(path, readFixture(t, "transcript_tui.jsonl"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := lastAssistantText(path); got != "RESUMED-REPLY" {
		t.Fatalf("got %q", got)
	}
	// A turn with no reply yet (interrupted) yields "", never an older turn's text.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"step_index":99,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"next"}` + "\n")
	_ = f.Close()
	if got := lastAssistantText(path); got != "" {
		t.Fatalf("after unanswered input got %q", got)
	}
}

func TestPreToolUseReply(t *testing.T) {
	shell := readFixture(t, "hooks/pre_tool_use.json")
	tool := func(name string) []byte {
		var p map[string]any
		_ = json.Unmarshal(shell, &p)
		p["toolCall"] = map[string]any{"id": "x", "name": name, "args": map[string]any{"Path": "/f"}}
		b, _ := json.Marshal(p)
		return b
	}
	mcp := func(server, name string) []byte {
		var p map[string]any
		_ = json.Unmarshal(shell, &p)
		p["toolCall"] = map[string]any{"id": "x", "name": "call_mcp_tool", "args": map[string]any{"ServerName": server, "ToolName": name, "Arguments": map[string]any{}}}
		b, _ := json.Marshal(p)
		return b
	}
	ask := `{"decision":"ask"}`
	tests := []struct {
		name   string
		stdin  []byte
		policy ToolPolicy
		want   string
	}{
		{"no policy passes through", shell, ToolPolicy{}, ask},
		{"read-only denies shell", shell, ToolPolicy{ReadOnly: true}, `{"decision":"deny","reason":"leo: this is a read-only session; run_command is not allowed"}`},
		{"read-only denies writes", tool("edit_file"), ToolPolicy{ReadOnly: true}, `{"decision":"deny","reason":"leo: this is a read-only session; edit_file is not allowed"}`},
		{"dispatched denies subagents", tool("invoke_subagent"), ToolPolicy{NoSubagents: true}, `{"decision":"deny","reason":"leo: dispatched sessions cannot start subagents; use leo_dispatch"}`},
		{"dispatched allows writes", tool("write_file"), ToolPolicy{NoSubagents: true}, ask},
		{"strip tmux rewrites the shell command", shell, ToolPolicy{StripTmux: true},
			`{"decision":"ask","overwrite":{"CommandLine":"unset TMUX TMUX_PANE\necho hi"}}`},
		{"strip tmux leaves other tools alone", tool("write_file"), ToolPolicy{StripTmux: true}, ask},
		{"unreadable payload passes through", []byte("junk"), ToolPolicy{ReadOnly: true}, `{"decision":"deny","reason":"leo: unreadable tool call in a read-only session"}`},
		{"unreadable payload without policy", []byte("junk"), ToolPolicy{}, ask},
		{"read-only allows file reads", tool("read_file"), ToolPolicy{ReadOnly: true}, ask},
		{"read-only denies agy's send_message", tool("send_message"), ToolPolicy{ReadOnly: true}, `{"decision":"deny","reason":"leo: this is a read-only session; send_message is not allowed"}`},
		{"read-only denies an unknown tool", tool("brand_new_tool"), ToolPolicy{ReadOnly: true}, `{"decision":"deny","reason":"leo: this is a read-only session; brand_new_tool is not allowed"}`},
		{"read-only allows a read-only leo MCP tool", mcp("leo", "leo_skill"), ToolPolicy{ReadOnly: true}, ask},
		{"read-only allows a plugin-namespaced leo MCP tool", mcp("leo_leo", "leo_list_agents"), ToolPolicy{ReadOnly: true}, ask},
		{"read-only denies an acting leo MCP tool", mcp("leo", "leo_send_message"), ToolPolicy{ReadOnly: true}, `{"decision":"deny","reason":"leo: this is a read-only session; leo MCP tool leo_send_message is not allowed"}`},
		{"read-only denies another MCP server", mcp("github", "leo_skill"), ToolPolicy{ReadOnly: true}, `{"decision":"deny","reason":"leo: this is a read-only session; MCP server github is not allowed"}`},
		{"read-only denies MCP resources", tool("read_resource"), ToolPolicy{ReadOnly: true}, `{"decision":"deny","reason":"leo: this is a read-only session; read_resource is not allowed"}`},
		{"dispatched passes MCP calls through", mcp("github", "create_issue"), ToolPolicy{NoSubagents: true, StripTmux: true}, ask},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := string(PreToolUseReply(tt.stdin, tt.policy)); got != tt.want {
				t.Fatalf("got  %s\nwant %s", got, tt.want)
			}
		})
	}
}

func TestPassThroughReply(t *testing.T) {
	if got := string(PassThroughReply("PreToolUse")); got != `{"decision":"ask"}` {
		t.Errorf("PreToolUse = %s", got)
	}
	for _, e := range []string{"SessionStart", "PreInvocation", "Stop", "Bogus"} {
		if got := string(PassThroughReply(e)); got != `{}` {
			t.Errorf("%s = %s", e, got)
		}
	}
}
