package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/harness/antigravity"
)

func agyFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "harness", "antigravity", "testdata", "hooks", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func clearAgyHookEnv(t *testing.T) {
	t.Helper()
	clearReportEnv(t)
	for _, k := range []string{"LEO_PROCESS_NAME", "LEO_READONLY", "TMUX", "LEO_AGY_SYSTEM_CONTEXT"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
}

func runAgyHook(t *testing.T, event, stdin string) string {
	t.Helper()
	cmd := newHookCmd()
	cmd.SetIn(strings.NewReader(stdin))
	var out, errOut strings.Builder
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"antigravity", event})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("hook %s: %v (stderr %s)", event, err, errOut.String())
	}
	if !json.Valid([]byte(out.String())) {
		t.Fatalf("hook %s stdout is not JSON: %q", event, out.String())
	}
	return strings.TrimSpace(out.String())
}

func agyDispatchEnv(t *testing.T, port string) {
	t.Helper()
	cfgPath := filepath.Join(t.TempDir(), "leo.yaml")
	portNum, _ := strconv.Atoi(port)
	if err := os.WriteFile(cfgPath, []byte("web:\n  port: "+strconv.Itoa(portNum)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LEO_DISPATCH_ID", "d-agy")
	t.Setenv("LEO_CONFIG", cfgPath)
	t.Setenv("LEO_PROCESS_NAME", "dispatch:d-agy")
	t.Setenv("LEO_API_TOKEN", "tok")
}

func TestAgyHookWithoutLeoEnvIsInert(t *testing.T) {
	clearAgyHookEnv(t)
	t.Setenv("TMUX", "/tmp/tmux-501/default,1,0") // the user's own tmux
	port, got := reportServer(t)
	_ = port
	if out := runAgyHook(t, "Stop", agyFixture(t, "stop.json")); out != `{}` {
		t.Errorf("Stop stdout = %s", out)
	}
	if out := runAgyHook(t, "PreToolUse", agyFixture(t, "pre_tool_use.json")); out != `{"decision":"ask"}` {
		t.Errorf("PreToolUse stdout = %s", out)
	}
	if out := runAgyHook(t, "SessionStart", "garbage"); out != `{}` {
		t.Errorf("bad stdin stdout = %s", out)
	}
	if n := len(got()); n != 0 {
		t.Fatalf("requests = %d, want 0", n)
	}
}

func TestAgyHookDispatchReportsTranslatedEvents(t *testing.T) {
	clearAgyHookEnv(t)
	port, got := reportServer(t)
	agyDispatchEnv(t, port)

	if out := runAgyHook(t, "PreInvocation", agyFixture(t, "pre_invocation_first.json")); out != `{}` {
		t.Errorf("stdout = %s", out)
	}
	runAgyHook(t, "PreInvocation", agyFixture(t, "pre_invocation.json")) // later model call: dropped
	runAgyHook(t, "Stop", agyFixture(t, "stop_error.json"))

	reqs := got()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2: %+v", len(reqs), reqs)
	}
	var events []string
	for _, r := range reqs {
		if r.path != "/api/dispatch/d-agy/report" || r.auth != "Bearer tok" {
			t.Fatalf("request = %+v", r)
		}
		var body struct {
			EventID string         `json:"event_id"`
			Payload map[string]any `json:"payload"`
		}
		if err := json.Unmarshal(r.body, &body); err != nil || body.EventID == "" {
			t.Fatalf("body = %s (%v)", r.body, err)
		}
		events = append(events, body.Payload["hook_event_name"].(string))
		if body.Payload["hook_event_name"] == "UserPromptSubmit" && body.Payload["prompt"] != "first prompt" {
			t.Errorf("prompt = %v", body.Payload["prompt"])
		}
	}
	if strings.Join(events, ",") != "UserPromptSubmit,Stop" {
		t.Fatalf("events = %v", events)
	}
}

func TestAgyHookReportFailureStillPrintsJSON(t *testing.T) {
	clearAgyHookEnv(t)
	agyDispatchEnv(t, "1") // nothing listens on port 1
	old := agyReportTimeout
	agyReportTimeout = 300 * time.Millisecond
	t.Cleanup(func() { agyReportTimeout = old })
	if out := runAgyHook(t, "Stop", agyFixture(t, "stop.json")); out != `{}` {
		t.Fatalf("stdout = %s", out)
	}
}

func TestAgyHookPreToolUsePolicy(t *testing.T) {
	clearAgyHookEnv(t)
	t.Setenv("LEO_PROCESS_NAME", "worker")
	shell := agyFixture(t, "pre_tool_use.json")

	if out := runAgyHook(t, "PreToolUse", shell); out != `{"decision":"ask"}` {
		t.Errorf("agent, no tmux: %s", out)
	}
	t.Setenv("TMUX", "/tmp/leo-tmux/leo,1,0")
	if out := runAgyHook(t, "PreToolUse", shell); !strings.Contains(out, `"CommandLine":"unset TMUX TMUX_PANE\necho hi"`) {
		t.Errorf("agent in tmux: %s", out)
	}
	t.Setenv("LEO_READONLY", "1")
	if out := runAgyHook(t, "PreToolUse", shell); !strings.HasPrefix(out, `{"decision":"deny"`) {
		t.Errorf("read-only: %s", out)
	}
}

func TestAgyHookSessionStartRecordsTheConversationForDiscovery(t *testing.T) {
	clearAgyHookEnv(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("LEO_PROCESS_NAME", "agy-agent")
	payload := agyFixture(t, "session_start.json")
	in, err := antigravity.ParseHookInput([]byte(payload))
	if err != nil || in.ConversationID == "" {
		t.Fatalf("fixture: %+v %v", in, err)
	}

	runAgyHook(t, "SessionStart", payload)

	env := map[string]string{"HOME": home}
	if got := antigravity.RecordedConversation(env, "agy-agent", time.Time{}); got != in.ConversationID {
		t.Fatalf("recorded conversation = %q, want %q", got, in.ConversationID)
	}
}

func TestAgyHookSessionStartInjectsLeosSystemContext(t *testing.T) {
	clearAgyHookEnv(t)
	t.Setenv("HOME", t.TempDir())
	payload := agyFixture(t, "session_start.json")

	t.Setenv("LEO_AGY_SYSTEM_CONTEXT", "use leo_send_message")
	if got := runAgyHook(t, "SessionStart", payload); got != `{}` {
		t.Fatalf("outside a leo session the hook must not inject, got %s", got)
	}

	t.Setenv("LEO_PROCESS_NAME", "agy-agent")
	want := `{"injectSteps":[{"systemMessage":{"systemMessage":"use leo_send_message"}}]}`
	if got := runAgyHook(t, "SessionStart", payload); got != want {
		t.Fatalf("reply = %s, want %s", got, want)
	}
}
