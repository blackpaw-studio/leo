package consult

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/harness"
	"github.com/blackpaw-studio/leo/internal/leomcp"
)

func TestEntryJSONUsesElapsedAndActiveSeconds(t *testing.T) {
	want := Entry{ID: "d-1", Status: StatusDone, Elapsed: 1500 * time.Millisecond, Active: 750 * time.Millisecond, Text: "done"}
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatalf("decoding wire JSON: %v", err)
	}
	if _, ok := wire["elapsed"]; ok {
		t.Fatalf("wire JSON contains legacy elapsed: %s", data)
	}
	if got := string(wire["elapsed_seconds"]); got != "1.5" {
		t.Fatalf("elapsed_seconds = %s, want 1.5", got)
	}
	if got := string(wire["active_seconds"]); got != "0.75" {
		t.Fatalf("active_seconds = %s, want 0.75", got)
	}
	var got Entry
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if got.Elapsed != want.Elapsed {
		t.Fatalf("Elapsed = %s, want %s", got.Elapsed, want.Elapsed)
	}
	if got.Active != want.Active {
		t.Fatalf("Active = %s, want %s", got.Active, want.Active)
	}
}

func TestEntryFromRecordIncludesLiveActiveTime(t *testing.T) {
	now := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	runningSince := now.Add(-2 * time.Second)
	rec := Record{ID: "d-1", Status: StatusRunning, StartedAt: now.Add(-10 * time.Second), ActiveSeconds: 1.5, RunningSince: &runningSince}
	got := entryFromRecord(rec, now)
	if got.Active != 3500*time.Millisecond {
		t.Fatalf("Active = %s, want 3.5s", got.Active)
	}
}

func testConfig() *config.Config {
	return &config.Config{Templates: map[string]config.TemplateConfig{
		"claude":      {Harness: "claude", Model: "opus"},
		"codex":       {Harness: "codex", Model: "gpt-5.3-codex"},
		"opencode":    {Harness: "opencode", Model: "anthropic/claude-sonnet-4-5"},
		"antigravity": {Harness: "antigravity", Model: "gemini-3.1-pro-low"},
		"pi":          {Harness: "pi", Model: "anthropic/claude-sonnet-4-5"},
	}}
}

func TestConsultValidation(t *testing.T) {
	d := NewDispatcher(nil)
	if _, err := d.Consult(context.Background(), testConfig(), Request{Template: "nope", Prompt: "q"}); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("expected unknown-template error, got %v", err)
	}
	if _, err := d.Consult(context.Background(), testConfig(), Request{Template: "claude", Model: "gpt-9-nano", Prompt: "q"}); err == nil {
		t.Fatal("expected model validation error")
	}
}

// TestConsultUnknownTemplateListsAvailable keeps the unknown-template error
// self-correcting: a caller that guessed a model name ("opus") instead of a
// template must be able to retry without a second tool call.
func TestConsultUnknownTemplateListsAvailable(t *testing.T) {
	d := NewDispatcher(nil)
	_, err := d.Consult(context.Background(), testConfig(), Request{Template: "opus", Prompt: "q"})
	if err == nil {
		t.Fatal("expected unknown-template error")
	}
	for _, want := range []string{"claude", "codex", "opencode"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should list available template %q", err, want)
		}
	}
}

func TestConsultAllHarnessesReturnSynchronousResult(t *testing.T) {
	tests := []struct {
		name       string
		output     string
		wantBinary string
		wantArgs   []string
	}{
		{"claude", `{"type":"result","result":"claude opinion","is_error":false}`, "claude", []string{"-p", "--output-format", "stream-json"}},
		{"codex", `{"type":"thread.started","thread_id":"t1"}
{"type":"item.completed","item":{"type":"agent_message","text":"codex opinion"}}`, "codex", []string{"exec", "--json", "--skip-git-repo-check"}},
		{"opencode", `{"type":"text","sessionID":"s1","part":{"text":"opencode opinion"}}`, "opencode", []string{"run", "--format", "json"}},
		{"antigravity", `{"conversation_id":"c1","status":"SUCCESS","response":"antigravity opinion","num_turns":1}`, "agy", []string{"--output-format", "json", "--print="}},
	}
	defer stubPrepareHeadless(func(harness.Harness, map[string]string, string) error { return nil })()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := NewDispatcher(nil)
			d.LeoMCP = leomcp.Server{Bin: "/opt/leo/bin/leo"}
			var gotBinary string
			var gotArgs []string
			d.ExecCommandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
				gotBinary, gotArgs = name, append([]string(nil), args...)
				return exec.CommandContext(ctx, "echo", tt.output)
			}
			result, err := d.Consult(context.Background(), testConfig(), Request{
				Template: tt.name, Prompt: "what do you think?", Cwd: t.TempDir(),
			})
			if err != nil {
				t.Fatalf("Consult: %v", err)
			}
			if result.Harness != tt.name || !strings.Contains(result.Text, tt.name+" opinion") {
				t.Fatalf("unexpected result %+v", result)
			}
			if !strings.Contains(gotBinary, tt.wantBinary) {
				t.Errorf("binary %q", gotBinary)
			}
			joined := strings.Join(gotArgs, " ")
			for _, want := range tt.wantArgs {
				if !strings.Contains(joined, want) {
					t.Errorf("args %v missing %q", gotArgs, want)
				}
			}
			if !strings.Contains(joined, preamble) || !strings.Contains(joined, "what do you think?") {
				t.Errorf("prompt missing from args: %v", gotArgs)
			}
		})
	}
}

func stubPrepareHeadless(fn func(harness.Harness, map[string]string, string) error) func() {
	prev := prepareHeadlessFn
	prepareHeadlessFn = fn
	return func() { prepareHeadlessFn = prev }
}

// Every headless run gets its harness's setup (agy: the leo plugin carrying
// the MCP server, system context and read-only guard) before it starts.
func TestConsultPreparesTheHarnessBeforeAHeadlessRun(t *testing.T) {
	var prepared []string
	defer stubPrepareHeadless(func(h harness.Harness, _ map[string]string, leoBin string) error {
		prepared = append(prepared, h.Name()+" "+leoBin)
		return nil
	})()
	d := NewDispatcher(nil)
	d.LeoMCP = leomcp.Server{Bin: "/opt/leo/bin/leo"}
	d.ExecCommandContext = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "echo", `{"conversation_id":"c1","status":"SUCCESS","response":"ok","num_turns":1}`)
	}
	if _, err := d.Consult(context.Background(), testConfig(), Request{Template: "antigravity", Prompt: "q", Cwd: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if len(prepared) != 1 || prepared[0] != "antigravity /opt/leo/bin/leo" {
		t.Fatalf("prepared = %v, want one antigravity setup with leo's binary", prepared)
	}

	defer stubPrepareHeadless(func(harness.Harness, map[string]string, string) error {
		return errors.New("agy plugin install failed")
	})()
	_, err := d.Consult(context.Background(), testConfig(), Request{Template: "antigravity", Prompt: "q", Cwd: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "agy plugin install failed") {
		t.Fatalf("a failed setup must fail the run, got %v", err)
	}
}

func TestConsultReturnsExecutionFailure(t *testing.T) {
	d := NewDispatcher(nil)
	d.ExecCommandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "false")
	}
	_, err := d.Consult(context.Background(), testConfig(), Request{Template: "claude", Prompt: "q", Cwd: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "failed") {
		t.Fatalf("expected execution failure, got %v", err)
	}
}

func TestConsultHonorsCallerCancellationWhileQueued(t *testing.T) {
	d := NewDispatcher(nil)
	for range DefaultMaxConcurrent {
		d.slots.TryAcquire()
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := d.Consult(ctx, testConfig(), Request{Template: "claude", Prompt: "q", Cwd: t.TempDir()})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
}
