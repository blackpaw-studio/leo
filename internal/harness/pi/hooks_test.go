package pi

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

type extPost struct {
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	Body    struct {
		EventID string         `json:"event_id"`
		Payload map[string]any `json:"payload"`
	} `json:"body"`
}

type extRun struct {
	Posts    []extPost `json:"posts"`
	Commands []string  `json:"commands"`
}

// runExtension replays testdata/events/<fixture>.jsonl against the embedded
// extension under node with env set (skips without node).
func runExtension(t *testing.T, fixture string, env ...string) extRun {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	ext := filepath.Join(t.TempDir(), "leo-turns.mjs")
	if err := os.WriteFile(ext, extensionSource, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, filepath.Join("testdata", "ext_harness.mjs"), ext, filepath.Join("testdata", "events", fixture+".jsonl"))
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}, env...)
	out, err := cmd.Output()
	if err != nil {
		stderr := ""
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = string(ee.Stderr)
		}
		t.Fatalf("harness: %v\n%s", err, stderr)
	}
	var run extRun
	if err := json.Unmarshal(out, &run); err != nil {
		t.Fatalf("harness output: %v\n%s", err, out)
	}
	return run
}

var dispatchEnv = []string{"LEO_DISPATCH_ID=d-1", "LEO_WEB_PORT=1234", "LEO_API_TOKEN=tok"}

const reportURL = "http://127.0.0.1:1234/api/dispatch/d-1/report"

func payloads(t *testing.T, run extRun) []map[string]any {
	t.Helper()
	seen := map[string]bool{}
	var out []map[string]any
	for _, p := range run.Posts {
		if p.URL != reportURL {
			t.Errorf("posted to %q, want %q", p.URL, reportURL)
		}
		if p.Headers["Authorization"] != "Bearer tok" {
			t.Errorf("Authorization = %q", p.Headers["Authorization"])
		}
		if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(p.Body.EventID) || seen[p.Body.EventID] {
			t.Errorf("event_id %q is not a fresh 32-hex id", p.Body.EventID)
		}
		seen[p.Body.EventID] = true
		out = append(out, p.Body.Payload)
	}
	return out
}

func TestExtensionReportsDispatchTurns(t *testing.T) {
	notLoggedIn := ErrNotLoggedIn.Error()
	const failed = `500: {"message":"fake upstream exploded","type":"server_error"}`
	tests := []struct {
		fixture string
		want    func(sid string) []map[string]any
	}{
		{"turn", func(s string) []map[string]any {
			return []map[string]any{
				{"hook_event_name": "SessionStart", "session_id": s, "source": "startup"},
				{"hook_event_name": "UserPromptSubmit", "session_id": s, "prompt": `CALL bash {"command":"echo hello"}`},
				{"hook_event_name": "PreToolUse", "session_id": s, "tool_name": "bash", "tool_use_id": "call_1796003207543"},
				{"hook_event_name": "PostToolUse", "session_id": s, "tool_name": "bash", "tool_use_id": "call_1796003207543"},
				{"hook_event_name": "Stop", "session_id": s, "last_assistant_message": "TOOL-RESULT: hello\n"},
				{"hook_event_name": "SessionEnd", "session_id": s, "reason": "quit"},
			}
		}},
		// pi retries a failed request itself; one Stop carrying the error
		// closes the turn once it gives up (dispatch tracking has no
		// StopFailure, and an open turn would read as still working).
		{"error", func(s string) []map[string]any {
			return []map[string]any{
				{"hook_event_name": "SessionStart", "session_id": s, "source": "startup"},
				{"hook_event_name": "UserPromptSubmit", "session_id": s, "prompt": "please fail"},
				{"hook_event_name": "Stop", "session_id": s, "last_assistant_message": "pi turn failed: " + failed, "error": failed},
				{"hook_event_name": "SessionEnd", "session_id": s, "reason": "quit"},
			}
		}},
		// Dispatch delivers only last_assistant_message, so a turn that
		// failed after partial output leads with its failure; the partial
		// reply follows.
		{"partial_error", func(s string) []map[string]any {
			return []map[string]any{
				{"hook_event_name": "SessionStart", "session_id": s, "source": "startup"},
				{"hook_event_name": "UserPromptSubmit", "session_id": s, "prompt": `CALL bash {"command":"echo hello"}`},
				{"hook_event_name": "PreToolUse", "session_id": s, "tool_name": "bash", "tool_use_id": "call_1796003207543"},
				{"hook_event_name": "PostToolUse", "session_id": s, "tool_name": "bash", "tool_use_id": "call_1796003207543"},
				{"hook_event_name": "Stop", "session_id": s, "last_assistant_message": "pi turn failed: " + failed + "\n\nChecking first.", "error": failed},
				{"hook_event_name": "SessionEnd", "session_id": s, "reason": "quit"},
			}
		}},
		// pi 1.7.0 with no credentials takes the prompt (input fires), prints
		// "No API key found for …" and goes idle without starting a turn, so
		// nothing would ever close it: the extension closes it as failed.
		{"no_auth", func(s string) []map[string]any {
			return []map[string]any{
				{"hook_event_name": "SessionStart", "session_id": s, "source": "startup"},
				{"hook_event_name": "UserPromptSubmit", "session_id": s, "prompt": "hello there"},
				{"hook_event_name": "Stop", "session_id": s, "last_assistant_message": notLoggedIn, "error": notLoggedIn},
				{"hook_event_name": "SessionEnd", "session_id": s, "reason": "quit"},
			}
		}},
		{"no_auth_error", func(s string) []map[string]any {
			return []map[string]any{
				{"hook_event_name": "SessionStart", "session_id": s, "source": "startup"},
				{"hook_event_name": "UserPromptSubmit", "session_id": s, "prompt": "hello there"},
				{"hook_event_name": "Stop", "session_id": s, "last_assistant_message": notLoggedIn, "error": notLoggedIn},
				{"hook_event_name": "SessionEnd", "session_id": s, "reason": "quit"},
			}
		}},
		// A stale auth snapshot with a key that resolves live is logged in.
		{"auth_live", func(s string) []map[string]any {
			return []map[string]any{
				{"hook_event_name": "SessionStart", "session_id": s, "source": "startup"},
				{"hook_event_name": "UserPromptSubmit", "session_id": s, "prompt": "hello there"},
				{"hook_event_name": "Stop", "session_id": s, "last_assistant_message": "ECHO n=1 last=hello there"},
				{"hook_event_name": "SessionEnd", "session_id": s, "reason": "quit"},
			}
		}},
		// An error that a retry recovered from is a plain Stop.
		{"retry_ok", func(s string) []map[string]any {
			return []map[string]any{
				{"hook_event_name": "SessionStart", "session_id": s, "source": "startup"},
				{"hook_event_name": "UserPromptSubmit", "session_id": s, "prompt": "retry me"},
				{"hook_event_name": "Stop", "session_id": s, "last_assistant_message": "ECHO n=1 last=retry me"},
				{"hook_event_name": "SessionEnd", "session_id": s, "reason": "quit"},
			}
		}},
		{"abort", func(s string) []map[string]any {
			return []map[string]any{
				{"hook_event_name": "SessionStart", "session_id": s, "source": "startup"},
				{"hook_event_name": "UserPromptSubmit", "session_id": s, "prompt": "hello there"},
				{"hook_event_name": "Interrupt", "session_id": s},
				{"hook_event_name": "SessionEnd", "session_id": s, "reason": "quit"},
			}
		}},
		// A prompt typed mid-turn steers the running turn: no new turn, no
		// early Stop, one Stop at the end.
		{"queued", func(s string) []map[string]any {
			return []map[string]any{
				{"hook_event_name": "SessionStart", "session_id": s, "source": "startup"},
				{"hook_event_name": "UserPromptSubmit", "session_id": s, "prompt": "first prompt"},
				{"hook_event_name": "Stop", "session_id": s, "last_assistant_message": "tick0 tick1 tick2 tick3 tick4 tick5 tick6 tick7 "},
				{"hook_event_name": "SessionEnd", "session_id": s, "reason": "quit"},
			}
		}},
		{"quit", func(s string) []map[string]any {
			return []map[string]any{
				{"hook_event_name": "SessionStart", "session_id": s, "source": "startup"},
				{"hook_event_name": "SessionEnd", "session_id": s, "reason": "quit"},
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.fixture, func(t *testing.T) {
			run := runExtension(t, tt.fixture, dispatchEnv...)
			got := payloads(t, run)
			want := tt.want(sessionIDOf(t, tt.fixture))
			if !reflect.DeepEqual(got, want) {
				gj, _ := json.MarshalIndent(got, "", " ")
				wj, _ := json.MarshalIndent(want, "", " ")
				t.Fatalf("posts\n got %s\nwant %s", gj, wj)
			}
		})
	}
}

func sessionIDOf(t *testing.T, fixture string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "events", fixture+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var first struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(strings.SplitN(string(b), "\n", 2)[0]), &first); err != nil {
		t.Fatal(err)
	}
	return first.ID
}

// Outside a leo dispatch (an agent, or the user's own pi) nothing is posted.
func TestExtensionIsInertWithoutDispatchEnv(t *testing.T) {
	for _, env := range [][]string{nil, {"LEO_DISPATCH_ID=d-1"}, {"LEO_DISPATCH_ID=d-1", "LEO_WEB_PORT=12x"}} {
		if run := runExtension(t, "turn", env...); len(run.Posts) != 0 {
			t.Errorf("env %v: posted %d reports", env, len(run.Posts))
		}
	}
}

// A failed turn-boundary report is retried with the same event id, so the
// daemon's dedup drops any copy that did land.
func TestExtensionRetriesAReportWithItsEventID(t *testing.T) {
	run := runExtension(t, "quit", append(dispatchEnv, "HARNESS_FAIL_FIRST=1")...)
	if len(run.Posts) != 3 {
		t.Fatalf("posts = %d, want the failed SessionStart, its retry and SessionEnd", len(run.Posts))
	}
	if run.Posts[0].Body.EventID != run.Posts[1].Body.EventID || run.Posts[0].Body.Payload["hook_event_name"] != "SessionStart" {
		t.Fatalf("retry did not repeat the event: %+v", run.Posts[:2])
	}
}

// The extension records the session id for the driver's discovery.
func TestExtensionRecordsSessionID(t *testing.T) {
	file := filepath.Join(t.TempDir(), "sub", sessionFileName)
	runExtension(t, "quit", EnvSessionFile+"="+file)
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(b)); got != sessionIDOf(t, "quit") {
		t.Fatalf("recorded %q, want %q", got, sessionIDOf(t, "quit"))
	}
}

// A bash command run inside leo's tmux must not see TMUX/TMUX_PANE: a bare
// `tmux kill-server` there would kill leo's server.
func TestExtensionStripsTmuxFromBash(t *testing.T) {
	run := runExtension(t, "turn", "TMUX=/tmp/tmux-501/leo,1,0", "TMUX_PANE=%3")
	if want := []string{"unset TMUX TMUX_PANE; echo hello"}; !reflect.DeepEqual(run.Commands, want) {
		t.Fatalf("bash commands = %q, want %q", run.Commands, want)
	}
	if run := runExtension(t, "turn"); !reflect.DeepEqual(run.Commands, []string{"echo hello"}) {
		t.Fatalf("without TMUX the command changed: %q", run.Commands)
	}
}

func TestTurnHooksAddNoArgs(t *testing.T) {
	args, err := Pi{}.TurnHooks([]string{"leo", "dispatch", "report"})
	if err != nil || len(args) != 0 {
		t.Fatalf("TurnHooks = %q, %v; the extension is already in every interactive argv", args, err)
	}
}
