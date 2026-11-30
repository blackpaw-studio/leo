package run

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/daemon"
	"github.com/blackpaw-studio/leo/internal/harness"
	claudeharness "github.com/blackpaw-studio/leo/internal/harness/claude"
	"github.com/blackpaw-studio/leo/internal/history"
	"github.com/blackpaw-studio/leo/internal/leomcp"
	"github.com/blackpaw-studio/leo/internal/observe"
	"github.com/blackpaw-studio/leo/internal/session"
	"github.com/blackpaw-studio/leo/internal/testenv"
)

// TestMain stubs lookPathFn so unit tests never depend on a host-installed
// harness binary (claude/codex/opencode) being present on PATH — CI runners
// don't have them. Individual tests (e.g. TestRunPrereqCheckFailsFast) may
// override lookPathFn to exercise the failure path, but must restore this
// default via defer rather than falling back to exec.LookPath.
func TestMain(m *testing.M) {
	lookPathFn = func(string) (string, error) {
		return "/test/bin/fake", nil
	}
	os.Exit(testenv.Main(m))
}

func TestAssemblePrompt(t *testing.T) {
	dir := t.TempDir()

	promptContent := "Check the inbox and summarize new emails."
	promptFile := filepath.Join(dir, "HEARTBEAT.md")
	os.WriteFile(promptFile, []byte(promptContent), 0644)

	cfg := &config.Config{HomePath: dir}

	tests := []struct {
		name       string
		task       config.TaskConfig
		wantSilent bool
	}{
		{
			name: "basic task",
			task: config.TaskConfig{
				Workspace:  dir,
				PromptFile: "HEARTBEAT.md",
			},
			wantSilent: false,
		},
		{
			name: "silent task",
			task: config.TaskConfig{
				Workspace:  dir,
				PromptFile: "HEARTBEAT.md",
				Silent:     true,
			},
			wantSilent: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prompt, err := assemblePrompt(cfg, tt.task)
			if err != nil {
				t.Fatal(err)
			}

			if !strings.Contains(prompt, promptContent) {
				t.Error("prompt should contain prompt file content")
			}

			// v0.3: channel-agnostic — prompt must not embed telegram-specific artifacts.
			forbidden := []string{
				"Telegram Notification Protocol",
				"$TELEGRAM_BOT_TOKEN",
				"api.telegram.org",
				"message_thread_id",
				"curl -s -X POST",
			}
			for _, s := range forbidden {
				if strings.Contains(prompt, s) {
					t.Errorf("prompt must not contain channel-specific artifact %q", s)
				}
			}

			if tt.wantSilent && !strings.Contains(prompt, "SILENT SCHEDULED RUN") {
				t.Error("silent task should contain preamble")
			}
			if !tt.wantSilent && strings.Contains(prompt, "SILENT SCHEDULED RUN") {
				t.Error("non-silent task should not contain preamble")
			}
		})
	}
}

func TestAssemblePromptPathTraversal(t *testing.T) {
	dir := t.TempDir()

	cfg := &config.Config{HomePath: dir}

	task := config.TaskConfig{Workspace: dir, PromptFile: "../../../etc/passwd"}

	_, err := assemblePrompt(cfg, task)
	if err == nil {
		t.Fatal("expected error for path traversal")
	}
	if !strings.Contains(err.Error(), "escapes workspace") {
		t.Errorf("error = %q, want to contain 'escapes workspace'", err.Error())
	}
}

func TestAssemblePromptRefusesSymlinkOutOfWorkspace(t *testing.T) {
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	if err := os.MkdirAll(ws, 0o750); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "operator.md")
	if err := os.WriteFile(outside, []byte("operator-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(ws, "task.md")); err != nil {
		t.Fatal(err)
	}

	got, err := assemblePrompt(&config.Config{HomePath: base}, config.TaskConfig{Workspace: ws, PromptFile: "task.md"})
	if err == nil || strings.Contains(got, "operator-secret") {
		t.Fatalf("assemblePrompt followed an escaping symlink: %q, %v", got, err)
	}
}

func TestAssemblePromptMissingFile(t *testing.T) {
	dir := t.TempDir()

	cfg := &config.Config{HomePath: dir}

	task := config.TaskConfig{Workspace: dir, PromptFile: "nonexistent.md"}

	_, err := assemblePrompt(cfg, task)
	if err == nil {
		t.Error("expected error for missing prompt file")
	}
}

func makeTestConfig(dir string, bypassPermissions bool) *config.Config {
	cfg := &config.Config{
		HomePath: dir,
		Defaults: config.DefaultsConfig{
			Model:    "sonnet",
			MaxTurns: 15,
		},
	}
	if bypassPermissions {
		cfg.Defaults.HarnessOptions = map[string]any{"bypass_permissions": true}
	}
	return cfg
}

func TestBuildArgs(t *testing.T) {
	dir := t.TempDir()
	// MCP config must be at <workspace>/config/mcp-servers.json.
	// Default workspace is <HomePath>/workspace, so create it there.
	mcpDir := filepath.Join(dir, "workspace", "config")
	os.MkdirAll(mcpDir, 0755)
	os.WriteFile(filepath.Join(mcpDir, "mcp-servers.json"), []byte(`{"mcpServers":{"test":{"command":"echo"}}}`), 0644)

	cfg := makeTestConfig(dir, true)
	task := config.TaskConfig{Model: "opus", MaxTurns: 20}
	args, _ := buildArgs(cfg, task, "mytask", "test prompt", "", nil, nil, leomcp.Server{})

	argsStr := strings.Join(args, " ")

	if strings.Contains(argsStr, "--agent") {
		t.Error("should not contain --agent flag")
	}
	if !strings.Contains(argsStr, "--model opus") {
		t.Error("should use task model override")
	}
	if !strings.Contains(argsStr, "--max-turns 20") {
		t.Error("should use task max-turns override")
	}
	if !strings.Contains(argsStr, "--dangerously-skip-permissions") {
		t.Error("missing permissions flag when bypass_permissions is true")
	}
	if !strings.Contains(argsStr, "--mcp-config") {
		t.Error("missing mcp-config when file exists")
	}
	if !strings.Contains(argsStr, "--add-dir") {
		t.Error("missing add-dir flag")
	}
	if !strings.Contains(argsStr, "--output-format stream-json") {
		t.Error("should use stream-json output format")
	}
	if !strings.Contains(argsStr, "--verbose") {
		t.Error("should include --verbose for stream-json output")
	}
}

func TestBuildArgsWithoutBypassPermissions(t *testing.T) {
	dir := t.TempDir()
	cfg := makeTestConfig(dir, false)

	args, _ := buildArgs(cfg, config.TaskConfig{}, "mytask", "test prompt", "", nil, nil, leomcp.Server{})
	argsStr := strings.Join(args, " ")

	if strings.Contains(argsStr, "--dangerously-skip-permissions") {
		t.Error("should not contain --dangerously-skip-permissions when bypass_permissions is false")
	}
}

// TestBuildArgsWithoutMCPConfig verifies the task's own, user-configured
// mcp-servers.json is skipped when the file doesn't exist. The leo MCP
// server's own --mcp-config (leo-mcp.json) is always wired in now regardless
// — a separate flag occurrence — so this only asserts no --mcp-config points
// at a user config file.
func TestBuildArgsWithoutMCPConfig(t *testing.T) {
	dir := t.TempDir()
	// No mcp-servers.json created

	cfg := makeTestConfig(dir, false)

	args, _ := buildArgs(cfg, config.TaskConfig{}, "mytask", "test prompt", "", nil, nil, leomcp.Server{})
	argsStr := strings.Join(args, " ")

	for i := 0; i < len(args)-1; i++ {
		if args[i] == "--mcp-config" && !strings.HasSuffix(args[i+1], "leo-mcp.json") {
			t.Errorf("should not contain --mcp-config pointing at a user config file when it doesn't exist; got %q", args[i+1])
		}
	}
	if !strings.Contains(argsStr, "--model sonnet") {
		t.Error("should use default model")
	}
	if !strings.Contains(argsStr, "--max-turns 15") {
		t.Error("should use default max-turns")
	}
}

func TestBuildArgsWithSessionID(t *testing.T) {
	dir := t.TempDir()
	cfg := makeTestConfig(dir, false)

	args, _ := buildArgs(cfg, config.TaskConfig{}, "mytask", "test prompt", "session-abc-123", nil, nil, leomcp.Server{})
	argsStr := strings.Join(args, " ")

	if !strings.Contains(argsStr, "--resume session-abc-123") {
		t.Error("should contain --resume with session ID")
	}
}

func TestBuildArgsWithoutSessionID(t *testing.T) {
	dir := t.TempDir()
	cfg := makeTestConfig(dir, false)

	args, _ := buildArgs(cfg, config.TaskConfig{}, "mytask", "test prompt", "", nil, nil, leomcp.Server{})
	argsStr := strings.Join(args, " ")

	if strings.Contains(argsStr, "--resume") {
		t.Error("should not contain --resume without session ID")
	}
	if strings.Contains(argsStr, "--continue") {
		t.Error("should not contain --continue")
	}
}

func TestBuildArgsIncludesDevChannels(t *testing.T) {
	dir := t.TempDir()
	cfg := makeTestConfig(dir, false)
	task := config.TaskConfig{
		DevChannels: []string{
			"plugin:blackpaw-telegram@blackpaw-plugins",
			"plugin:experimental@local-dev",
		},
	}

	args, _ := buildArgs(cfg, task, "mytask", "test prompt", "", nil, nil, leomcp.Server{})

	count := 0
	for i, a := range args {
		if a == "--dangerously-load-development-channels" && i+1 < len(args) {
			count++
		}
	}
	if count != 2 {
		t.Errorf("expected 2 --dangerously-load-development-channels flags, got %d: %v", count, args)
	}
}

func TestIsSessionError(t *testing.T) {
	tests := []struct {
		name   string
		result harness.Result
		output string
		want   bool
	}{
		{
			name:   "session not found in result",
			result: harness.Result{Text: "Session not found"},
			want:   true,
		},
		{
			name:   "invalid session in output",
			result: harness.Result{},
			output: "Error: invalid session ID",
			want:   true,
		},
		{
			name:   "expired session",
			result: harness.Result{Text: "session expired"},
			want:   true,
		},
		{
			name:   "unrelated error",
			result: harness.Result{Text: "model overloaded"},
			want:   false,
		},
		{
			name:   "empty",
			result: harness.Result{},
			want:   false,
		},
		// Pinning the raw-scan gating (finding: MINOR #3): the raw-output
		// fallback scan must only run when the parsed result carried no text
		// of its own. A result that did produce text ("did some work") must
		// not be second-guessed by a raw-output substring match, even when
		// that raw output happens to contain a stale-session phrase — e.g.
		// conversational text describing what happened, or a later unrelated
		// log line.
		{
			name:   "non-empty result text suppresses raw-scan fallback",
			result: harness.Result{Text: "did some work"},
			output: "did some work; by the way, no conversation found in an unrelated log line",
			want:   false,
		},
		// Inverse: when the parsed result carries no text at all (empty
		// Text and no Errors — e.g. claude crashed before emitting a result
		// event), the raw-scan fallback is the only signal available and
		// must still catch a stale-session phrase in the combined output.
		{
			name:   "empty result fields fall back to raw-scan match",
			result: harness.Result{},
			output: "fatal: no conversation found for session abc123",
			want:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isSessionError(tt.result, []byte(tt.output))
			if got != tt.want {
				t.Errorf("isSessionError() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPreview(t *testing.T) {
	dir := t.TempDir()
	// Default workspace is <HomePath>/workspace; create prompt file there.
	ws := filepath.Join(dir, "workspace")
	os.MkdirAll(ws, 0755)
	os.WriteFile(filepath.Join(ws, "HEARTBEAT.md"), []byte("Check inbox"), 0644)

	cfg := &config.Config{
		HomePath: dir,
		Defaults: config.DefaultsConfig{
			Model:    "sonnet",
			MaxTurns: 15,
		},
		Tasks: map[string]config.TaskConfig{
			"heartbeat": {
				Schedule:   "0 * * * *",
				PromptFile: "HEARTBEAT.md",
				Model:      "opus",
			},
		},
	}

	prompt, args, err := Preview(cfg, "heartbeat", nil, leomcp.Server{})
	if err != nil {
		t.Fatalf("Preview(, leomcp.Server{}) error: %v", err)
	}

	if !strings.Contains(prompt, "Check inbox") {
		t.Error("prompt should contain file content")
	}

	argsStr := strings.Join(args, " ")
	if !strings.Contains(argsStr, "--model opus") {
		t.Error("args should contain task model override")
	}
}

func TestPreviewTaskNotFound(t *testing.T) {
	cfg := &config.Config{Tasks: map[string]config.TaskConfig{}}

	_, _, err := Preview(cfg, "nonexistent", nil, leomcp.Server{})
	if err == nil {
		t.Fatal("expected error for nonexistent task")
	}
}

func TestRunTaskNotFound(t *testing.T) {
	cfg := &config.Config{
		Tasks: map[string]config.TaskConfig{},
	}

	err := Run(cfg, "nonexistent", nil, leomcp.Server{})
	if err == nil {
		t.Fatal("expected error for nonexistent task")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("error = %q, want to contain 'not found'", err.Error())
	}
}

func TestRunSuccess(t *testing.T) {
	orig := execCommand
	defer func() { execCommand = orig }()

	dir := t.TempDir()
	// Default workspace is <HomePath>/workspace; create prompt file there.
	ws := filepath.Join(dir, "workspace")
	os.MkdirAll(ws, 0755)
	os.WriteFile(filepath.Join(ws, "task.md"), []byte("test prompt"), 0644)

	execCommand = func(name string, args ...string) *exec.Cmd {
		return exec.Command("echo", "task output")
	}

	cfg := &config.Config{
		HomePath: dir,
		Defaults: config.DefaultsConfig{Model: "sonnet", MaxTurns: 15},
		Tasks: map[string]config.TaskConfig{
			"mytask": {PromptFile: "task.md", Schedule: "0 * * * *", Enabled: true},
		},
	}

	err := Run(cfg, "mytask", nil, leomcp.Server{})
	if err != nil {
		t.Fatalf("Run(, leomcp.Server{}) error: %v", err)
	}

	// Verify log was written; logs now go to state/logs/mytask-*.log
	logFiles, err := filepath.Glob(filepath.Join(dir, "state", "logs", "mytask-*.log"))
	if err != nil {
		t.Fatalf("globbing logs: %v", err)
	}
	if len(logFiles) == 0 {
		t.Fatal("no log files found")
	}
	logData, err := os.ReadFile(logFiles[0])
	if err != nil {
		t.Fatalf("reading log: %v", err)
	}
	if !strings.Contains(string(logData), "task output") {
		t.Errorf("log = %q, want to contain 'task output'", string(logData))
	}
}

func TestRunCommandError(t *testing.T) {
	orig := execCommand
	defer func() { execCommand = orig }()

	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	os.MkdirAll(ws, 0755)
	os.WriteFile(filepath.Join(ws, "task.md"), []byte("test prompt"), 0644)

	execCommand = func(name string, args ...string) *exec.Cmd {
		return exec.Command("false")
	}

	cfg := &config.Config{
		HomePath: dir,
		Defaults: config.DefaultsConfig{Model: "sonnet", MaxTurns: 15},
		Tasks: map[string]config.TaskConfig{
			"mytask": {PromptFile: "task.md", Schedule: "0 * * * *", Enabled: true},
		},
	}

	err := Run(cfg, "mytask", nil, leomcp.Server{})
	if err == nil {
		t.Fatal("Run(, leomcp.Server{}) should return error when command fails")
	}
	if !strings.Contains(err.Error(), "claude exited with error") {
		t.Errorf("error = %q, want to contain 'claude exited with error'", err.Error())
	}
}

// TestRunMissingPromptFile guards finding #2: a failure between
// publishTaskRunStarted and the main attempt loop (here, assemblePrompt)
// must still publish a terminal event and record history — otherwise the run
// log reports a phantom in-flight run forever and stream consumers wait for
// an event that never comes.
func TestRunMissingPromptFile(t *testing.T) {
	orig := execCommand
	defer func() {
		execCommand = orig
		SetPublisher(nil)
	}()

	dir := t.TempDir()

	cfg := &config.Config{
		HomePath: dir,
		Defaults: config.DefaultsConfig{Model: "sonnet", MaxTurns: 15},
		Tasks: map[string]config.TaskConfig{
			"mytask": {PromptFile: "nonexistent.md", Schedule: "0 * * * *"},
		},
	}

	pub := &recordingPublisher{}
	SetPublisher(pub)

	err := Run(cfg, "mytask", nil, leomcp.Server{})
	if err == nil {
		t.Fatal("Run(, leomcp.Server{}) should return error for missing prompt file")
	}
	if !strings.Contains(err.Error(), "assembling prompt") {
		t.Errorf("error = %q, want to contain 'assembling prompt'", err.Error())
	}

	if len(pub.events) != 2 {
		t.Fatalf("expected a started+failed event pair, got %d: %+v", len(pub.events), pub.events)
	}
	if pub.events[0].Type != observe.EventTaskRunStarted {
		t.Fatalf("expected first event to be EventTaskRunStarted, got %s", pub.events[0].Type)
	}
	failed, ok := pub.events[1].Payload.(*observe.TaskRunPayload)
	if !ok || pub.events[1].Type != observe.EventTaskRunFailed {
		t.Fatalf("expected a terminal EventTaskRunFailed event, got %s (%T)", pub.events[1].Type, pub.events[1].Payload)
	}
	if failed.Run.Status != observe.RunFailed {
		t.Fatalf("expected RunFailed, got %s", failed.Run.Status)
	}

	hist := history.NewStore(dir)
	entries := hist.GetAll("mytask")
	if len(entries) != 1 {
		t.Fatalf("expected a history record for the aborted run, got %d entries", len(entries))
	}
	if entries[0].ExitCode == 0 {
		t.Fatalf("expected a nonzero exit code recorded, got %d", entries[0].ExitCode)
	}
}

// TestRunNotifyOnFailInvokesChannelChild verifies that a failing task with
// NotifyOnFail + Channels triggers a second claude invocation after the main
// task run, and that the child invocation receives LEO_CHANNELS via the env.
func TestRunNotifyOnFailInvokesChannelChild(t *testing.T) {
	stubFailureCards(t, nil)
	orig := execCommand
	defer func() { execCommand = orig }()

	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	os.MkdirAll(ws, 0755)
	os.WriteFile(filepath.Join(ws, "task.md"), []byte("test prompt"), 0644)

	var invocations int
	var sawNotifyArgs bool
	execCommand = func(name string, args ...string) *exec.Cmd {
		invocations++
		// The notify child invocation is short and has --max-turns 3 + acceptEdits.
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "--max-turns 3") && strings.Contains(joined, "--permission-mode acceptEdits") {
			sawNotifyArgs = true
			return exec.Command("true") // notify-on-fail child succeeds quickly
		}
		return exec.Command("false") // main task fails
	}

	cfg := &config.Config{
		HomePath: dir,
		Defaults: config.DefaultsConfig{Model: "sonnet", MaxTurns: 15},
		Tasks: map[string]config.TaskConfig{
			"mytask": {
				PromptFile:   "task.md",
				Schedule:     "0 * * * *",
				Enabled:      true,
				NotifyOnFail: true,
				Channels:     []string{"plugin:telegram@claude-plugins-official"},
			},
		},
	}

	err := Run(cfg, "mytask", nil, leomcp.Server{})
	if err == nil {
		t.Fatal("Run(, leomcp.Server{}) should return error when main command fails")
	}
	if invocations < 2 {
		t.Errorf("expected at least 2 exec invocations (main + notify), got %d", invocations)
	}
	if !sawNotifyArgs {
		t.Error("expected notify-on-fail child invocation with --max-turns 3 + acceptEdits")
	}
}

// TestRunNotifyOnFailSkippedWithoutChannels verifies that NotifyOnFail is a
// no-op when the task has no channels configured.
func TestRunNotifyOnFailSkippedWithoutChannels(t *testing.T) {
	stubFailureCards(t, nil)
	orig := execCommand
	defer func() { execCommand = orig }()

	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	os.MkdirAll(ws, 0755)
	os.WriteFile(filepath.Join(ws, "task.md"), []byte("test prompt"), 0644)

	var invocations int
	execCommand = func(name string, args ...string) *exec.Cmd {
		invocations++
		return exec.Command("false")
	}

	cfg := &config.Config{
		HomePath: dir,
		Defaults: config.DefaultsConfig{Model: "sonnet", MaxTurns: 15},
		Tasks: map[string]config.TaskConfig{
			"mytask": {
				PromptFile:   "task.md",
				Schedule:     "0 * * * *",
				Enabled:      true,
				NotifyOnFail: true,
				// No Channels set
			},
		},
	}

	_ = Run(cfg, "mytask", nil, leomcp.Server{})
	if invocations != 1 {
		t.Errorf("expected exactly 1 exec invocation (no notify without channels), got %d", invocations)
	}
}

// stubFailureCards swaps the failure-card reporter for one that records each
// request, returning err; it restores the real one when the test ends.
func stubFailureCards(t *testing.T, err error) *[]daemon.TaskFailureRequest {
	t.Helper()
	var cards []daemon.TaskFailureRequest
	orig := reportTaskFailure
	reportTaskFailure = func(_ context.Context, _ string, req daemon.TaskFailureRequest) error {
		cards = append(cards, req)
		return err
	}
	t.Cleanup(func() { reportTaskFailure = orig })
	return &cards
}

// A oneshot task that exhausts its attempts with notify_on_fail posts a chat
// card with or without channels; the channel notification still fires when
// channels are set, and a failing reporter never changes the run's result.
func TestRunPostsFailureCard(t *testing.T) {
	cases := map[string]struct {
		notify    bool
		channels  []string
		reportErr error
		wantCards int
		wantExecs int
	}{
		"notify with channels":       {notify: true, channels: []string{"plugin:telegram@claude-plugins-official"}, wantCards: 1, wantExecs: 3},
		"notify without channels":    {notify: true, wantCards: 1, wantExecs: 2},
		"notify off":                 {wantCards: 0, wantExecs: 2},
		"reporter failure is benign": {notify: true, reportErr: errors.New("daemon down"), wantCards: 1, wantExecs: 2},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			cards := stubFailureCards(t, c.reportErr)
			orig := execCommand
			defer func() { execCommand = orig }()

			dir := t.TempDir()
			ws := filepath.Join(dir, "workspace")
			os.MkdirAll(ws, 0755)
			os.WriteFile(filepath.Join(ws, "task.md"), []byte("test prompt"), 0644)

			var execs int
			execCommand = func(name string, args ...string) *exec.Cmd {
				execs++
				if strings.Contains(strings.Join(args, " "), "--max-turns 3") {
					return exec.Command("true") // the notify-on-fail child
				}
				return exec.Command("false")
			}
			cfg := &config.Config{
				HomePath: dir,
				Defaults: config.DefaultsConfig{Model: "sonnet", MaxTurns: 15},
				Tasks: map[string]config.TaskConfig{
					"mytask": {PromptFile: "task.md", Schedule: "0 * * * *", Enabled: true, Retries: 1, NotifyOnFail: c.notify, Channels: c.channels},
				},
			}

			err := Run(cfg, "mytask", nil, leomcp.Server{})
			if err == nil || !strings.Contains(err.Error(), "claude exited with error") {
				t.Fatalf("Run err = %v, want the claude error", err)
			}
			if len(*cards) != c.wantCards {
				t.Fatalf("cards = %d, want %d", len(*cards), c.wantCards)
			}
			// Retries: 1 means two main attempts, plus the notify child when channels are set.
			if execs != c.wantExecs {
				t.Errorf("execs = %d, want %d", execs, c.wantExecs)
			}
			if c.wantCards == 0 {
				return
			}
			got := (*cards)[0]
			logDir := filepath.Join(dir, "state", "logs")
			if got.Task != "mytask" || !strings.HasPrefix(got.RunID, "mytask-") || got.Attempts != 2 ||
				!strings.Contains(got.Error, "exit status 1") || filepath.Dir(got.LogPath) != logDir {
				t.Errorf("card = %+v", got)
			}
			if _, statErr := os.Stat(got.LogPath); statErr != nil {
				t.Errorf("log file: %v", statErr)
			}
		})
	}
}

// TestRunStaleSessionFallbackRealWorldOutput reproduces the exact real-world
// claude output when a resumed session's transcript has been cleaned up: a
// stderr line "No conversation found with session ID: ..." followed by a
// stream-json result event of subtype "error_during_execution" that carries
// the message in the "errors" array (no "result" field). isSessionError must
// recognize this shape, the runner must clear the stale session and retry
// without --resume in the same attempt, and store the new session id from
// the successful fresh run.
func TestRunStaleSessionFallbackRealWorldOutput(t *testing.T) {
	orig := execCommand
	defer func() { execCommand = orig }()

	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	os.MkdirAll(ws, 0755)
	os.WriteFile(filepath.Join(ws, "task.md"), []byte("test prompt"), 0644)

	staleSessionID := "a3813644-1111-2222-3333-444455556666"
	staleOutput := "No conversation found with session ID: " + staleSessionID + "\n" +
		`{"type":"result","subtype":"error_during_execution","is_error":true,"num_turns":0,"session_id":"` +
		staleSessionID + `","errors":["No conversation found with session ID: ` + staleSessionID + `"]}` + "\n"
	freshOutput := `{"type":"result","subtype":"success","is_error":false,"num_turns":1,"session_id":"fresh-session-999","result":"done"}` + "\n"

	staleFile := filepath.Join(dir, "stale.out")
	freshFile := filepath.Join(dir, "fresh.out")
	os.WriteFile(staleFile, []byte(staleOutput), 0644)
	os.WriteFile(freshFile, []byte(freshOutput), 0644)

	var invocations int
	execCommand = func(name string, args ...string) *exec.Cmd {
		invocations++
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "--resume") {
			return exec.Command("sh", "-c", "cat "+staleFile+"; exit 1")
		}
		return exec.Command("sh", "-c", "cat "+freshFile)
	}

	cfg := &config.Config{
		HomePath: dir,
		Defaults: config.DefaultsConfig{Model: "sonnet", MaxTurns: 15},
		Tasks: map[string]config.TaskConfig{
			"mytask": {PromptFile: "task.md", Schedule: "0 * * * *", Enabled: true},
		},
	}

	sessions := session.NewStore(dir)
	if err := sessions.Set("task:mytask", staleSessionID); err != nil {
		t.Fatalf("seeding stale session: %v", err)
	}

	err := Run(cfg, "mytask", sessions, leomcp.Server{})
	if err != nil {
		t.Fatalf("Run(, leomcp.Server{}) should succeed after stale-session fallback, got: %v", err)
	}
	if invocations != 2 {
		t.Fatalf("expected 2 exec invocations (resume + fresh retry), got %d", invocations)
	}

	newSID, _, getErr := sessions.Get("task:mytask")
	if getErr != nil {
		t.Fatalf("reading session after run: %v", getErr)
	}
	if newSID != "fresh-session-999" {
		t.Errorf("stored session id = %q, want %q", newSID, "fresh-session-999")
	}
}

func TestWriteLog(t *testing.T) {
	dir := t.TempDir()

	cfg := &config.Config{
		HomePath: dir,
	}

	filename := "test-task-20260410-120000.log"
	if err := writeLogFile(cfg, filename, []byte("test output")); err != nil {
		t.Fatal(err)
	}

	// Logs now go into state/logs/
	logPath := filepath.Join(dir, "state", "logs", filename)
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}

	if string(data) != "test output" {
		t.Errorf("log content = %q, want %q", string(data), "test output")
	}
}

func TestAcquireTaskLock(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "state", "test.lock")

	// First acquire should succeed
	if err := acquireTaskLock(lockPath); err != nil {
		t.Fatalf("first acquireTaskLock() error: %v", err)
	}

	// Lock file should contain our PID
	data, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatalf("reading lock file: %v", err)
	}
	wantPid := fmt.Sprintf("%d", os.Getpid())
	if string(data) != wantPid {
		t.Errorf("lock file = %q, want %q", string(data), wantPid)
	}

	// Second acquire should fail (same PID is still alive)
	if err := acquireTaskLock(lockPath); err == nil {
		t.Fatal("second acquireTaskLock() should fail when lock is held")
	}

	// Release and reacquire should work
	releaseTaskLock(lockPath)
	if err := acquireTaskLock(lockPath); err != nil {
		t.Fatalf("acquireTaskLock() after release error: %v", err)
	}
	releaseTaskLock(lockPath)
}

func TestAcquireTaskLockStaleLock(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "state", "test.lock")

	// Create state dir and write a lock file with a dead PID
	os.MkdirAll(filepath.Dir(lockPath), 0750)
	// PID 2147483647 is unlikely to be a real running process
	os.WriteFile(lockPath, []byte("2147483647"), 0600)

	// Should succeed because the lock is stale
	if err := acquireTaskLock(lockPath); err != nil {
		t.Fatalf("acquireTaskLock() with stale lock error: %v", err)
	}

	// Verify it wrote our PID
	data, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatalf("reading lock file: %v", err)
	}
	wantPid := fmt.Sprintf("%d", os.Getpid())
	if string(data) != wantPid {
		t.Errorf("lock file = %q, want %q", string(data), wantPid)
	}

	releaseTaskLock(lockPath)
}

func TestReleaseTaskLockNoFile(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "nonexistent.lock")

	// Should not panic or error
	releaseTaskLock(lockPath)
}

func TestRunConcurrencyGuard(t *testing.T) {
	orig := execCommand
	defer func() { execCommand = orig }()

	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	os.MkdirAll(ws, 0755)
	os.WriteFile(filepath.Join(ws, "task.md"), []byte("test prompt"), 0644)

	cfg := &config.Config{
		HomePath: dir,
		Defaults: config.DefaultsConfig{Model: "sonnet", MaxTurns: 15},
		Tasks: map[string]config.TaskConfig{
			"mytask": {PromptFile: "task.md", Schedule: "0 * * * *", Enabled: true},
		},
	}

	// Pre-create a lock file with our own PID (simulating already-running task)
	stateDir := filepath.Join(dir, "state")
	os.MkdirAll(stateDir, 0750)
	lockPath := filepath.Join(stateDir, "mytask.lock")
	os.WriteFile(lockPath, []byte(fmt.Sprintf("%d", os.Getpid())), 0600)

	err := Run(cfg, "mytask", nil, leomcp.Server{})
	if err == nil {
		t.Fatal("Run(, leomcp.Server{}) should fail when task is already running")
	}
	if !strings.Contains(err.Error(), "already running") {
		t.Errorf("error = %q, want to contain 'already running'", err.Error())
	}

	// Clean up lock
	os.Remove(lockPath)
}

func TestBuildArgsInjectsMessagingAwareness(t *testing.T) {
	cfg := &config.Config{HomePath: t.TempDir(), Web: config.WebConfig{Enabled: true}}
	args, _ := buildArgs(cfg, config.TaskConfig{}, "mytask", "do the thing", "sess-1", nil, nil, leomcp.Server{})

	found := false
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "--append-system-prompt" && strings.Contains(args[i+1], "leo_send_message") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected messaging awareness in task args; got %v", args)
	}
}

// TestLeoMCPEnv covers the always-non-nil env: web disabled, web enabled but
// no token file, web enabled with a blank token file, and web enabled with a
// readable non-empty token file. LEO_API_TOKEN is present only in the last
// case; the other three still get LEO_PROCESS_NAME (and LEO_WEB_PORT when
// cfg is non-nil), just without a live token.
func TestLeoMCPEnv(t *testing.T) {
	t.Run("task run identity for leo chat", func(t *testing.T) {
		cfg := &config.Config{HomePath: t.TempDir()}
		env := leoMCPEnv(cfg, "mytask", "run-42")
		if env["LEO_TASK"] != "mytask" || env["LEO_RUN_ID"] != "run-42" {
			t.Errorf("LEO_TASK/LEO_RUN_ID = %q/%q, want mytask/run-42", env["LEO_TASK"], env["LEO_RUN_ID"])
		}
		if _, ok := leoMCPEnv(cfg, "mytask", "")["LEO_RUN_ID"]; ok {
			t.Error("LEO_RUN_ID must be absent when there is no run (prompt preview)")
		}
	})

	t.Run("web disabled", func(t *testing.T) {
		dir := t.TempDir()
		cfg := &config.Config{HomePath: dir, Web: config.WebConfig{Enabled: false}}
		os.MkdirAll(cfg.StatePath(), 0750)
		os.WriteFile(filepath.Join(cfg.StatePath(), "agent.token"), []byte("tok123"), 0600)

		env := leoMCPEnv(cfg, "mytask", "")
		if env["LEO_PROCESS_NAME"] != "task:mytask" {
			t.Errorf("LEO_PROCESS_NAME = %q, want task:mytask", env["LEO_PROCESS_NAME"])
		}
		if _, ok := env["LEO_API_TOKEN"]; ok {
			t.Errorf("expected no LEO_API_TOKEN when web disabled, got env=%v", env)
		}
	})

	t.Run("web enabled, no token file", func(t *testing.T) {
		dir := t.TempDir()
		cfg := &config.Config{HomePath: dir, Web: config.WebConfig{Enabled: true}}

		env := leoMCPEnv(cfg, "mytask", "")
		if _, ok := env["LEO_API_TOKEN"]; ok {
			t.Errorf("expected no LEO_API_TOKEN when token file missing, got env=%v", env)
		}
	})

	t.Run("web enabled, empty token file", func(t *testing.T) {
		dir := t.TempDir()
		cfg := &config.Config{HomePath: dir, Web: config.WebConfig{Enabled: true}}
		os.MkdirAll(cfg.StatePath(), 0750)
		os.WriteFile(filepath.Join(cfg.StatePath(), "agent.token"), []byte("   \n"), 0600)

		env := leoMCPEnv(cfg, "mytask", "")
		if _, ok := env["LEO_API_TOKEN"]; ok {
			t.Errorf("expected no LEO_API_TOKEN when token file is blank, got env=%v", env)
		}
	})

	t.Run("web enabled, token present", func(t *testing.T) {
		dir := t.TempDir()
		cfg := &config.Config{HomePath: dir, Web: config.WebConfig{Enabled: true, Port: 9999}}
		os.MkdirAll(cfg.StatePath(), 0750)
		os.WriteFile(filepath.Join(cfg.StatePath(), "agent.token"), []byte("tok123\n"), 0600)

		env := leoMCPEnv(cfg, "mytask", "")
		if env["LEO_PROCESS_NAME"] != "task:mytask" {
			t.Errorf("LEO_PROCESS_NAME = %q, want %q", env["LEO_PROCESS_NAME"], "task:mytask")
		}
		if env["LEO_WEB_PORT"] != "9999" {
			t.Errorf("LEO_WEB_PORT = %q, want %q", env["LEO_WEB_PORT"], "9999")
		}
		if env["LEO_API_TOKEN"] != "tok123" {
			t.Errorf("LEO_API_TOKEN = %q, want %q (whitespace-trimmed)", env["LEO_API_TOKEN"], "tok123")
		}
	})
}

// TestBuildArgsWiresLeoMCPWithoutToken verifies buildArgs (and by extension
// Preview, which shares this code path) still wires in the leo MCP server
// when no readable token is available, even though cfg.Web.Enabled is true —
// the server self-selects local-only mode from the missing token at runtime.
func TestBuildArgsWiresLeoMCPWithoutToken(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{HomePath: dir, Web: config.WebConfig{Enabled: true}}
	// No api.token file written.

	leoEnv := leoMCPEnv(cfg, "mytask", "")
	args, _ := buildArgs(cfg, config.TaskConfig{}, "mytask", "do the thing", "", leoEnv, nil, leomcp.Server{})
	found := false
	for i, a := range args {
		if a == "--mcp-config" && i+1 < len(args) && strings.HasSuffix(args[i+1], "leo-mcp.json") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected leo MCP config wired in even without a readable token; args=%v", args)
	}
}

// TestBuildArgsIncludesLeoMCPWithToken verifies buildArgs wires in the leo
// MCP server when web is enabled and a readable non-empty token is present.
func TestBuildArgsIncludesLeoMCPWithToken(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{HomePath: dir, Web: config.WebConfig{Enabled: true}}
	os.MkdirAll(cfg.StatePath(), 0750)
	os.WriteFile(filepath.Join(cfg.StatePath(), "agent.token"), []byte("tok123"), 0600)

	leoEnv := leoMCPEnv(cfg, "mytask", "")
	args, _ := buildArgs(cfg, config.TaskConfig{}, "mytask", "do the thing", "", leoEnv, nil, leomcp.Server{})
	found := false
	for i, a := range args {
		if a == "--mcp-config" && i+1 < len(args) && strings.HasSuffix(args[i+1], "leo-mcp.json") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected leo MCP config wired in when token is readable; args=%v", args)
	}
}

// TestRunPassesLeoMCPEnvToExecuteCommand verifies Run(, leomcp.Server{}) injects
// LEO_PROCESS_NAME/LEO_WEB_PORT/LEO_API_TOKEN into the spawned claude's
// environment when the leo MCP gate passes.
func TestRunPassesLeoMCPEnvToExecuteCommand(t *testing.T) {
	orig := execCommand
	defer func() { execCommand = orig }()

	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	os.MkdirAll(ws, 0755)
	os.WriteFile(filepath.Join(ws, "task.md"), []byte("test prompt"), 0644)

	cfg := &config.Config{
		HomePath: dir,
		Defaults: config.DefaultsConfig{Model: "sonnet", MaxTurns: 15},
		Web:      config.WebConfig{Enabled: true, Port: 8888},
		Tasks: map[string]config.TaskConfig{
			"mytask": {PromptFile: "task.md", Schedule: "0 * * * *", Enabled: true},
		},
	}
	os.MkdirAll(cfg.StatePath(), 0750)
	os.WriteFile(filepath.Join(cfg.StatePath(), "agent.token"), []byte("tok-xyz"), 0600)

	execCommand = func(name string, args ...string) *exec.Cmd {
		// executeCommand sets cmd.Env after the seam returns the *exec.Cmd;
		// printing the actual process env (via `env`) is how we observe it.
		return exec.Command("sh", "-c", "env")
	}

	err := Run(cfg, "mytask", nil, leomcp.Server{})
	if err != nil {
		t.Fatalf("Run(, leomcp.Server{}) error: %v", err)
	}

	logFiles, _ := filepath.Glob(filepath.Join(dir, "state", "logs", "mytask-*.log"))
	if len(logFiles) == 0 {
		t.Fatal("no log files found")
	}
	logData, err := os.ReadFile(logFiles[0])
	if err != nil {
		t.Fatalf("reading log: %v", err)
	}
	got := string(logData)
	if !strings.Contains(got, "LEO_PROCESS_NAME=task:mytask") {
		t.Errorf("log missing LEO_PROCESS_NAME:\n%s", got)
	}
	if !strings.Contains(got, "LEO_WEB_PORT=8888") {
		t.Errorf("log missing LEO_WEB_PORT:\n%s", got)
	}
	if !strings.Contains(got, "LEO_API_TOKEN=tok-xyz") {
		t.Errorf("log missing LEO_API_TOKEN:\n%s", got)
	}
	// CLAUDE_CODE_ENTRYPOINT is no longer injected unconditionally by
	// executeCommand — it now rides in via claude's own Env() (merged as
	// harnessEnv by runTaskAttempt), so a claude task's child env must still
	// carry it.
	if !strings.Contains(got, "CLAUDE_CODE_ENTRYPOINT=cli") {
		t.Errorf("log missing CLAUDE_CODE_ENTRYPOINT=cli (claude's own Env()):\n%s", got)
	}
}

// TestRunInjectsTaskEnvWithLeoMCPPrecedence verifies task.Env reaches the
// spawned claude's environment (e.g. for targeting a custom endpoint via
// ANTHROPIC_BASE_URL/ANTHROPIC_AUTH_TOKEN), and that the leo MCP env wins on
// key collision so task config can never shadow the leo MCP wiring.
func TestRunInjectsTaskEnvWithLeoMCPPrecedence(t *testing.T) {
	orig := execCommand
	defer func() { execCommand = orig }()

	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	os.MkdirAll(ws, 0755)
	os.WriteFile(filepath.Join(ws, "task.md"), []byte("test prompt"), 0644)

	cfg := &config.Config{
		HomePath: dir,
		Defaults: config.DefaultsConfig{Model: "sonnet", MaxTurns: 15},
		Web:      config.WebConfig{Enabled: true, Port: 8888},
		Tasks: map[string]config.TaskConfig{
			"mytask": {
				PromptFile: "task.md",
				Schedule:   "0 * * * *",
				Enabled:    true,
				Env: config.LiteralEnv(map[string]string{
					"ANTHROPIC_BASE_URL":   "https://x.example",
					"ANTHROPIC_AUTH_TOKEN": "sk-t",
					"LEO_PROCESS_NAME":     "should-not-win",
				}),
			},
		},
	}
	os.MkdirAll(cfg.StatePath(), 0750)
	os.WriteFile(filepath.Join(cfg.StatePath(), "agent.token"), []byte("tok-xyz"), 0600)

	execCommand = func(name string, args ...string) *exec.Cmd {
		return exec.Command("sh", "-c", "env")
	}

	if err := Run(cfg, "mytask", nil, leomcp.Server{}); err != nil {
		t.Fatalf("Run(, leomcp.Server{}) error: %v", err)
	}

	logFiles, _ := filepath.Glob(filepath.Join(dir, "state", "logs", "mytask-*.log"))
	if len(logFiles) == 0 {
		t.Fatal("no log files found")
	}
	logData, err := os.ReadFile(logFiles[0])
	if err != nil {
		t.Fatalf("reading log: %v", err)
	}
	got := string(logData)
	if !strings.Contains(got, "ANTHROPIC_BASE_URL=https://x.example") {
		t.Errorf("log missing task.Env ANTHROPIC_BASE_URL:\n%s", got)
	}
	if !strings.Contains(got, "ANTHROPIC_AUTH_TOKEN=sk-t") {
		t.Errorf("log missing task.Env ANTHROPIC_AUTH_TOKEN:\n%s", got)
	}
	// leo MCP env wins on key collision.
	if !strings.Contains(got, "LEO_PROCESS_NAME=task:mytask") {
		t.Errorf("expected leo MCP env to win over task.Env on key collision:\n%s", got)
	}
	if strings.Contains(got, "LEO_PROCESS_NAME=should-not-win") {
		t.Errorf("task.Env unexpectedly overrode leo MCP env:\n%s", got)
	}
}

// TestRunTaskEnvOverridesHarnessEnv verifies task.Env takes precedence over
// harness-injected env (e.g. claude's own CLAUDE_CODE_ENTRYPOINT) while the
// leo MCP env still wins over both — see runTaskAttempt's
// mergeEnvMaps(harnessEnv, taskEnv, leoEnv) ordering.
func TestRunTaskEnvOverridesHarnessEnv(t *testing.T) {
	orig := execCommand
	defer func() { execCommand = orig }()

	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	os.MkdirAll(ws, 0755)
	os.WriteFile(filepath.Join(ws, "task.md"), []byte("test prompt"), 0644)

	cfg := &config.Config{
		HomePath: dir,
		Defaults: config.DefaultsConfig{Model: "sonnet", MaxTurns: 15},
		Web:      config.WebConfig{Enabled: true, Port: 8888},
		Tasks: map[string]config.TaskConfig{
			"mytask": {
				PromptFile: "task.md",
				Schedule:   "0 * * * *",
				Enabled:    true,
				Env: config.LiteralEnv(map[string]string{
					"CLAUDE_CODE_ENTRYPOINT": "custom",
					"LEO_PROCESS_NAME":       "should-not-win",
				}),
			},
		},
	}
	os.MkdirAll(cfg.StatePath(), 0750)
	os.WriteFile(filepath.Join(cfg.StatePath(), "agent.token"), []byte("tok-xyz"), 0600)

	execCommand = func(name string, args ...string) *exec.Cmd {
		return exec.Command("sh", "-c", "env")
	}

	if err := Run(cfg, "mytask", nil, leomcp.Server{}); err != nil {
		t.Fatalf("Run(, leomcp.Server{}) error: %v", err)
	}

	logFiles, _ := filepath.Glob(filepath.Join(dir, "state", "logs", "mytask-*.log"))
	if len(logFiles) == 0 {
		t.Fatal("no log files found")
	}
	logData, err := os.ReadFile(logFiles[0])
	if err != nil {
		t.Fatalf("reading log: %v", err)
	}
	got := string(logData)

	// task.Env deliberately overrides the harness-injected CLAUDE_CODE_ENTRYPOINT.
	if !strings.Contains(got, "CLAUDE_CODE_ENTRYPOINT=custom") {
		t.Errorf("expected task.Env to override harness-injected CLAUDE_CODE_ENTRYPOINT:\n%s", got)
	}
	if strings.Contains(got, "CLAUDE_CODE_ENTRYPOINT=cli") {
		t.Errorf("harness-injected CLAUDE_CODE_ENTRYPOINT should have been overridden by task.Env:\n%s", got)
	}

	// leo MCP env still wins over a task.Env attempt to shadow it.
	if !strings.Contains(got, "LEO_PROCESS_NAME=task:mytask") {
		t.Errorf("expected leo MCP env to win over task.Env on key collision:\n%s", got)
	}
	if strings.Contains(got, "LEO_PROCESS_NAME=should-not-win") {
		t.Errorf("task.Env unexpectedly overrode leo MCP env:\n%s", got)
	}
}

func TestExecuteCommandInjectsExtraEnv(t *testing.T) {
	orig := execCommand
	t.Cleanup(func() { execCommand = orig })
	execCommand = func(name string, args ...string) *exec.Cmd { return exec.Command("env") }

	out, err := executeCommand(context.Background(), "claude", t.TempDir(), nil, nil, nil,
		map[string]string{"ANTHROPIC_BASE_URL": "https://x.example", "ANTHROPIC_AUTH_TOKEN": "sk-t"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "ANTHROPIC_BASE_URL=https://x.example") ||
		!strings.Contains(string(out), "ANTHROPIC_AUTH_TOKEN=sk-t") {
		t.Fatalf("extra env missing from spawned env:\n%s", out)
	}
}

func TestExecuteCommandNoExtraEnv(t *testing.T) {
	orig := execCommand
	t.Cleanup(func() { execCommand = orig })
	execCommand = func(name string, args ...string) *exec.Cmd { return exec.Command("env") }

	t.Setenv("ANTHROPIC_BASE_URL", "")
	os.Unsetenv("ANTHROPIC_BASE_URL")

	out, err := executeCommand(context.Background(), "claude", t.TempDir(), nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "ANTHROPIC_BASE_URL=") {
		t.Fatalf("unexpected extra env:\n%s", out)
	}
}

// TestChannelMCPPrefixes covers the channel-id -> MCP-server-prefix mapping:
// "plugin:<name>@<marketplace>" configured channels correspond to MCP servers
// reported as "plugin:<name>:<server-name>".
func TestChannelMCPPrefixes(t *testing.T) {
	tests := []struct {
		name     string
		channels []string
		dev      []string
		want     []string
	}{
		{
			name:     "single channel",
			channels: []string{"plugin:blackpaw-telegram@blackpaw-studio/claude-plugins"},
			want:     []string{"plugin:blackpaw-telegram:"},
		},
		{
			name:     "channels and dev channels combined, dedup",
			channels: []string{"plugin:blackpaw-telegram@marketplace-a"},
			dev:      []string{"plugin:blackpaw-telegram@marketplace-b", "plugin:experimental@local-dev"},
			want:     []string{"plugin:blackpaw-telegram:", "plugin:experimental:"},
		},
		{
			name:     "empty",
			channels: nil,
			want:     nil,
		},
		{
			name:     "malformed channel id skipped",
			channels: []string{"not-a-plugin-id", "plugin:no-at-sign", "plugin:@nothing"},
			want:     nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := channelMCPPrefixes(tt.channels, tt.dev)
			if len(got) != len(tt.want) {
				t.Fatalf("channelMCPPrefixes() = %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("channelMCPPrefixes()[%d] = %q, want %q", i, got[i], tt.want[i])
				}
			}
		})
	}
}

// TestRunChannelMCPInitFailureRetriesAndRecordsHistory verifies that a
// channel plugin's MCP server reporting status "failed" in the init event
// causes the runner to kill the process, retry up to maxChannelInitAttempts
// times without clearing the session or consuming the task's own retry
// budget, and ultimately record history with ReasonChannelInit when every
// attempt (including the extra channel-init retries) fails the same way.
func TestRunChannelMCPInitFailureRetriesAndRecordsHistory(t *testing.T) {
	orig := execCommand
	defer func() { execCommand = orig }()

	// Speed the test up: skip the real 2s backoff between channel-init retries.
	origBackoff := channelInitBackoff
	channelInitBackoff = 0
	defer func() { channelInitBackoff = origBackoff }()

	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	os.MkdirAll(ws, 0755)
	os.WriteFile(filepath.Join(ws, "task.md"), []byte("test prompt"), 0644)

	initFailedLine := `{"type":"system","subtype":"init","mcp_servers":[{"name":"plugin:blackpaw-telegram:blackpaw-telegram","status":"failed"}]}`

	var invocations int
	execCommand = func(name string, args ...string) *exec.Cmd {
		invocations++
		// Emit the failed-init event then sleep; the monitor should kill us
		// before the sleep completes.
		return exec.Command("sh", "-c", "echo '"+initFailedLine+"'; sleep 5")
	}

	cfg := &config.Config{
		HomePath: dir,
		Defaults: config.DefaultsConfig{Model: "sonnet", MaxTurns: 15},
		Tasks: map[string]config.TaskConfig{
			"mytask": {
				PromptFile: "task.md",
				Schedule:   "0 * * * *",
				Enabled:    true,
				Channels:   []string{"plugin:blackpaw-telegram@blackpaw-studio/claude-plugins"},
			},
		},
	}

	err := Run(cfg, "mytask", nil, leomcp.Server{})
	if err == nil {
		t.Fatal("Run(, leomcp.Server{}) should return error when channel MCP init keeps failing")
	}
	if !errors.Is(err, errChannelMCPInit) {
		t.Errorf("expected error to wrap errChannelMCPInit, got: %v", err)
	}
	// 1 initial attempt + maxChannelInitAttempts (2) extra retries = 3.
	wantInvocations := 1 + maxChannelInitAttempts
	if invocations != wantInvocations {
		t.Errorf("invocations = %d, want %d", invocations, wantInvocations)
	}

	hist := history.NewStore(cfg.HomePath)
	entry := hist.Get("mytask")
	if entry == nil {
		t.Fatal("expected a history entry")
	}
	if entry.Reason != history.ReasonChannelInit {
		t.Errorf("history reason = %q, want %q", entry.Reason, history.ReasonChannelInit)
	}
}

// TestRunChannelMCPInitNonMatchingServerNoAbort verifies that an init event
// reporting a failed MCP server that does NOT correspond to any configured
// channel plugin does not trigger the channel-init abort/retry path.
func TestRunChannelMCPInitNonMatchingServerNoAbort(t *testing.T) {
	orig := execCommand
	defer func() { execCommand = orig }()

	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	os.MkdirAll(ws, 0755)
	os.WriteFile(filepath.Join(ws, "task.md"), []byte("test prompt"), 0644)

	// A failed MCP server that isn't one of the task's configured channels.
	initLine := `{"type":"system","subtype":"init","mcp_servers":[{"name":"plugin:some-other-plugin:some-other-plugin","status":"failed"}]}`
	resultLine := `{"type":"result","session_id":"sess-ok","result":"done","is_error":false}`

	var invocations int
	execCommand = func(name string, args ...string) *exec.Cmd {
		invocations++
		return exec.Command("sh", "-c", "echo '"+initLine+"'; echo '"+resultLine+"'")
	}

	cfg := &config.Config{
		HomePath: dir,
		Defaults: config.DefaultsConfig{Model: "sonnet", MaxTurns: 15},
		Tasks: map[string]config.TaskConfig{
			"mytask": {
				PromptFile: "task.md",
				Schedule:   "0 * * * *",
				Enabled:    true,
				Channels:   []string{"plugin:blackpaw-telegram@blackpaw-studio/claude-plugins"},
			},
		},
	}

	err := Run(cfg, "mytask", nil, leomcp.Server{})
	if err != nil {
		t.Fatalf("Run(, leomcp.Server{}) should succeed when the failed MCP server doesn't match a configured channel: %v", err)
	}
	if invocations != 1 {
		t.Errorf("invocations = %d, want 1 (no channel-init abort/retry)", invocations)
	}
}

// runExecuteCommandWithDeadline runs executeCommand in a goroutine and fails
// the test if it doesn't return within bound — used by the hang-regression
// tests below so assertions never depend on exact kill timing, only on
// executeCommand returning promptly relative to a generous ceiling.
func runExecuteCommandWithDeadline(t *testing.T, bound time.Duration, ctx context.Context, workDir string, args []string, channelInitPrefixes []string) ([]byte, error) {
	t.Helper()
	type result struct {
		out []byte
		err error
	}
	resCh := make(chan result, 1)
	go func() {
		out, err := executeCommand(ctx, "claude", workDir, args, nil, nil, nil, channelInitPrefixes)
		resCh <- result{out, err}
	}()

	select {
	case r := <-resCh:
		return r.out, r.err
	case <-time.After(bound):
		t.Fatalf("executeCommand did not return within %s — likely hung", bound)
		return nil, nil
	}
}

// TestExecuteCommandDrainsPipeAfterScannerOverflow is the regression test for
// finding 1 (CRITICAL): a single stream-json line exceeding the channel-init
// monitor's scanner buffer cap used to make `for scanner.Scan()` exit on
// bufio.ErrTooLong while nothing else read the io.Pipe, blocking the
// MultiWriter's write into it forever and hanging cmd.Wait() (and therefore
// executeCommand) even though the child had already finished writing and
// exited. executeCommand must now drain the pipe after the scan loop ends so
// the child is never blocked, and the full output (oversized line included)
// must still be captured via the independent syncBuffer.
func TestExecuteCommandDrainsPipeAfterScannerOverflow(t *testing.T) {
	orig := execCommand
	t.Cleanup(func() { execCommand = orig })

	// Shrink the cap so the test doesn't need a multi-megabyte fixture to
	// exceed it.
	origMax := maxScannerBufferSize
	maxScannerBufferSize = 1024
	t.Cleanup(func() { maxScannerBufferSize = origMax })

	oversized := strings.Repeat("x", 4096)
	execCommand = func(name string, args ...string) *exec.Cmd {
		script := fmt.Sprintf("echo '%s'; echo done-marker; exit 0", oversized)
		return exec.Command("sh", "-c", script)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	out, err := runExecuteCommandWithDeadline(t, 8*time.Second, ctx, t.TempDir(), nil, []string{"plugin:doesnotmatter:"})
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if !strings.Contains(string(out), oversized) {
		t.Error("expected the oversized line to be captured in output")
	}
	if !strings.Contains(string(out), "done-marker") {
		t.Error("expected output written after the oversized line to be captured too")
	}
}

// TestExecuteCommandKillsGrandchildOnChannelInitFailure is the regression
// test for finding 8, pinning both the pgid-based kill (finding 2/4's
// always-Setpgid child) and the no-hang property together: the fake child
// backgrounds a grandchild that inherits (and holds open) the stdout pipe,
// then reports a failed channel MCP init and sleeps. If the kill only
// reached the direct child (not its process group), the orphaned grandchild
// would keep the stdout pipe's write end open and cmd.Wait() would hang
// waiting for EOF that never comes.
//
// Both the direct child's and the backgrounded grandchild's sleeps are long
// (30s) relative to the elapsed-time assertion below (~5s): a prior version
// of this test used sleep 5, which happened to expire *under* the 8s hang
// bound, so a reverted pgid-kill (an unkilled grandchild just running to
// completion on its own) still made the test pass — the hang bound alone
// didn't actually exercise the regression. With 30s sleeps, a leaked
// grandchild blows well past both the hang bound and the elapsed-time
// assertion, so the test fails on either a hang or on being slow, not only
// on a hang.
func TestExecuteCommandKillsGrandchildOnChannelInitFailure(t *testing.T) {
	orig := execCommand
	t.Cleanup(func() { execCommand = orig })

	initFailedLine := `{"type":"system","subtype":"init","mcp_servers":[{"name":"plugin:blackpaw-telegram:blackpaw-telegram","status":"failed"}]}`

	execCommand = func(name string, args ...string) *exec.Cmd {
		script := "(sleep 30 >&2 &); echo '" + initFailedLine + "'; sleep 30"
		return exec.Command("sh", "-c", script)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	start := time.Now()
	_, err := runExecuteCommandWithDeadline(t, 8*time.Second, ctx, t.TempDir(), nil, []string{"plugin:blackpaw-telegram:"})
	elapsed := time.Since(start)

	if !errors.Is(err, errChannelMCPInit) {
		t.Errorf("expected errChannelMCPInit, got %v", err)
	}
	// The kill should complete in well under a second; 5s is a generous
	// ceiling that still fails fast if the grandchild leaks and its 30s
	// sleep is what actually let the process (and cmd.Wait) finish.
	if elapsed >= 5*time.Second {
		t.Errorf("executeCommand took %s to return, want < 5s — grandchild likely leaked and ran to completion instead of being killed", elapsed)
	}
}

// TestExecuteCommandInterruptReachesProcessSpawnedAfterTheSignal is the
// regression test for the flake in
// TestRunInterruptStopsImmediatelyWithoutRetryOrNotify.
//
// A forwarded SIGINT/SIGTERM used to be delivered to the child's process group
// exactly once. kill() was already hardened against the "straggler" race with
// a resend loop; the forwarding path was not, and that asymmetry was the bug.
//
// A single kill(-pgid) only reaches processes that exist in the group at that
// instant, and the process that actually matters may not exist yet: the
// interrupt lands microseconds after cmd.Start(), before the child has forked
// the worker holding stdout. That is not hypothetical — `sh -c "sleep 30"`
// under dash (Linux CI) *forks* its worker rather than exec'ing it, and dash
// *catches* SIGINT and keeps waiting instead of dying. Observed on a
// reproduced failure: kill(-pgid, SIGINT) returned success, yet both `sh` and
// its `sleep` were still alive, the `sleep` still at SIG_DFL — proof it was
// forked after the signal and never received one. It then ran to completion
// holding the stdout pipe open, so cmd.Wait() blocked for the child's full
// lifetime. macOS never reproduced it because its `sh` is bash, which execs
// the worker instead of forking it, leaving no window.
//
// The fake child models that shape deterministically on every platform rather
// than racing for it: it traps SIGINT (so it survives the signal, as dash
// does) and only then spawns the long-lived worker that holds stdout — i.e.
// the worker is guaranteed to be created *after* the signal was delivered.
// With one-shot delivery, executeCommand blocks for the worker's full 30s.
func TestExecuteCommandInterruptReachesProcessSpawnedAfterTheSignal(t *testing.T) {
	origExec := execCommand
	t.Cleanup(func() { execCommand = origExec })

	origNotify := signalNotifyFn
	t.Cleanup(func() { signalNotifyFn = origNotify })

	// Buffered generously: a blocking stub would deadlock executeCommand
	// before cmd.Wait() and turn any unexpected extra spawn into an opaque
	// hang rather than a legible failure.
	registered := make(chan chan<- os.Signal, 8)
	signalNotifyFn = func(c chan<- os.Signal, sig ...os.Signal) {
		registered <- c
	}

	dir := t.TempDir()
	readyFile := filepath.Join(dir, "trap-installed")
	caughtEarlyFile := filepath.Join(dir, "caught-before-worker-spawned")

	execCommand = func(name string, args ...string) *exec.Cmd {
		// The readiness marker is written only after the trap is installed, so
		// the test can guarantee the signal lands on a child that survives it.
		// Without the handshake the RED state is itself a race: on macOS the
		// interrupt beats the shell to installing its trap, the child dies on
		// the spot, and the test passes vacuously against the very code it is
		// meant to pin.
		//
		// trap: survive the interrupt the way dash does while waiting on a
		// foreground child. The first sleep is the window the signal lands in;
		// it is long so that a loaded runner cannot push the signal past it.
		// The second sleep is the worker — spawned strictly after the signal,
		// so it can only ever be reached by a *resent* one. Being interrupted
		// cuts the first sleep short, so the generous window costs no runtime.
		//
		// The trap records *which phase* it fired in. Landing the signal in
		// phase 2 would mean the worker already existed and got signaled
		// directly — the test would then pass even with the fix reverted, so
		// that case has to be detectable rather than silently green.
		// Paths travel via the environment rather than being interpolated into
		// the script, so nothing here depends on quoting a temp-dir path
		// correctly inside an already-single-quoted trap body.
		const script = `phase=1; trap '[ "$phase" = 1 ] && : > "$LEO_TEST_CAUGHT_EARLY"' INT; ` +
			`: > "$LEO_TEST_READY"; sleep 3; phase=2; sleep 30`
		return exec.Command("sh", "-c", script)
	}

	// Long enough that the deadline can never be what ends the child — only
	// the forwarded signal can.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	resCh := make(chan error, 1)
	go func() {
		// A non-empty channelInitPrefixes activates the io.Pipe stdout
		// monitor, matching the configuration under which the hang was
		// observed: cmd.Wait() cannot return until every pipe holder exits.
		env := map[string]string{
			"LEO_TEST_READY":        readyFile,
			"LEO_TEST_CAUGHT_EARLY": caughtEarlyFile,
		}
		_, err := executeCommand(ctx, "claude", dir, nil, nil, nil, env, []string{"plugin:doesnotmatter:"})
		resCh <- err
	}()

	var sigCh chan<- os.Signal
	select {
	case sigCh = <-registered:
	case <-time.After(5 * time.Second):
		t.Fatal("signalNotifyFn was never invoked — executeCommand did not register a signal handler")
	}

	waitDeadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		if time.Now().After(waitDeadline) {
			t.Fatal("child never reported its SIGINT trap as installed")
		}
		time.Sleep(2 * time.Millisecond)
	}
	sigCh <- syscall.SIGINT

	start := time.Now()
	select {
	case err := <-resCh:
		if !errors.Is(err, errInterrupted) {
			t.Errorf("err = %v, want errInterrupted", err)
		}
		// The worker sleeps 30s. Returning anywhere near that means it was
		// never signaled and simply ran to completion, so bound the return
		// well under it — passing must mean the signal actually reached it.
		if elapsed := time.Since(start); elapsed >= 10*time.Second {
			t.Errorf("executeCommand took %s to return, want < 10s — the process spawned after the interrupt was never signaled and ran to completion", elapsed)
		}
		// Guards against a vacuous pass: without this, a signal that arrived
		// late enough to hit the worker directly would satisfy every
		// assertion above while exercising none of the resend logic.
		if _, err := os.Stat(caughtEarlyFile); err != nil {
			t.Error("the interrupt did not land before the worker was spawned, so this run never exercised the resend path — the assertions above proved nothing")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("executeCommand did not return after the interrupt — the forwarded signal never reached the process spawned after it")
	}
}

// TestExecuteCommandInterruptEscalatesToSIGKILL pins the backstop half of the
// interrupt fix: a child that simply refuses to die on SIGINT must still be
// brought down, so an interrupt can never leave the caller blocked. Without
// escalation the only thing ending this child is its own 30s sleep.
//
// `trap ” INT` sets SIG_IGN, which children inherit — so nothing in the
// group can be killed by any number of resent SIGINTs, and only the SIGKILL
// escalation can end it.
func TestExecuteCommandInterruptEscalatesToSIGKILL(t *testing.T) {
	origExec := execCommand
	t.Cleanup(func() { execCommand = origExec })

	origNotify := signalNotifyFn
	t.Cleanup(func() { signalNotifyFn = origNotify })

	// Shrink the grace period so the test doesn't wait out the production
	// value. This is the knob interruptGracePeriod is a var for.
	origGrace := interruptGracePeriod
	interruptGracePeriod = 300 * time.Millisecond
	t.Cleanup(func() { interruptGracePeriod = origGrace })

	registered := make(chan chan<- os.Signal, 8)
	signalNotifyFn = func(c chan<- os.Signal, sig ...os.Signal) {
		registered <- c
	}

	dir := t.TempDir()
	execCommand = func(name string, args ...string) *exec.Cmd {
		const script = `trap '' INT; : > "$LEO_TEST_READY"; sleep 30`
		return exec.Command("sh", "-c", script)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	readyFile := filepath.Join(dir, "ignoring-sigint")
	resCh := make(chan error, 1)
	go func() {
		env := map[string]string{"LEO_TEST_READY": readyFile}
		_, err := executeCommand(ctx, "claude", dir, nil, nil, nil, env, nil)
		resCh <- err
	}()

	var sigCh chan<- os.Signal
	select {
	case sigCh = <-registered:
	case <-time.After(5 * time.Second):
		t.Fatal("signalNotifyFn was never invoked — executeCommand did not register a signal handler")
	}

	waitDeadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		if time.Now().After(waitDeadline) {
			t.Fatal("child never reported that it is ignoring SIGINT")
		}
		time.Sleep(2 * time.Millisecond)
	}
	sigCh <- syscall.SIGINT

	start := time.Now()
	select {
	case err := <-resCh:
		if !errors.Is(err, errInterrupted) {
			t.Errorf("err = %v, want errInterrupted", err)
		}
		// Generous relative to the 300ms grace but far below the child's 30s
		// sleep, so passing can only mean the escalation did the killing.
		if elapsed := time.Since(start); elapsed >= 10*time.Second {
			t.Errorf("executeCommand took %s to return, want < 10s — SIGKILL escalation did not fire", elapsed)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("executeCommand did not return — a child ignoring SIGINT was never escalated to SIGKILL")
	}
}

// TestRunStaleSessionInAttemptRetryTimeoutReason is the regression test for
// finding 3: the in-attempt stale-session retry (runTaskAttempt) shares the
// same per-attempt context/deadline as the initial --resume spawn. If the
// *retry* (not the initial spawn) is what hits the deadline, the recorded
// history reason must still be "timeout", not a generic "failure" — which
// requires deriving the reason from the final error (errors.Is against
// context.DeadlineExceeded) rather than a flag captured right after the
// initial spawn.
func TestRunStaleSessionInAttemptRetryTimeoutReason(t *testing.T) {
	orig := execCommand
	defer func() { execCommand = orig }()

	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	os.MkdirAll(ws, 0755)
	os.WriteFile(filepath.Join(ws, "task.md"), []byte("test prompt"), 0644)

	staleSessionID := "aaaa-bbbb-cccc"
	staleOutput := "No conversation found with session ID: " + staleSessionID + "\n" +
		`{"type":"result","subtype":"error_during_execution","is_error":true,"session_id":"` +
		staleSessionID + `","errors":["No conversation found with session ID: ` + staleSessionID + `"]}` + "\n"
	staleFile := filepath.Join(dir, "stale.out")
	os.WriteFile(staleFile, []byte(staleOutput), 0644)

	execCommand = func(name string, args ...string) *exec.Cmd {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "--resume") {
			// Initial spawn: fails fast with a stale-session error, well
			// within the task's short timeout.
			return exec.Command("sh", "-c", "cat "+staleFile+"; exit 1")
		}
		// In-attempt retry (no --resume): sleeps well past the timeout so
		// the shared per-attempt context deadline fires during the retry,
		// not the initial spawn.
		return exec.Command("sh", "-c", "sleep 2")
	}

	cfg := &config.Config{
		HomePath: dir,
		Defaults: config.DefaultsConfig{Model: "sonnet", MaxTurns: 15},
		Tasks: map[string]config.TaskConfig{
			"mytask": {PromptFile: "task.md", Schedule: "0 * * * *", Enabled: true, Timeout: "200ms"},
		},
	}

	sessions := session.NewStore(dir)
	if err := sessions.Set("task:mytask", staleSessionID); err != nil {
		t.Fatalf("seeding stale session: %v", err)
	}

	err := Run(cfg, "mytask", sessions, leomcp.Server{})
	if err == nil {
		t.Fatal("Run(, leomcp.Server{}) should return an error when the in-attempt retry times out")
	}

	hist := history.NewStore(cfg.HomePath)
	entry := hist.Get("mytask")
	if entry == nil {
		t.Fatal("expected a history entry")
	}
	if entry.Reason != history.ReasonTimeout {
		t.Errorf("history reason = %q, want %q (in-attempt retry hit the deadline)", entry.Reason, history.ReasonTimeout)
	}
}

// TestRunChannelInitExhaustionDoesNotClearSession is the regression test for
// finding 7: once the free channel-init retries (maxChannelInitAttempts) are
// exhausted and a further channel-init failure starts consuming the task's
// own retry budget, the next attempt must NOT clear a perfectly valid
// session — the failure says nothing about whether the session itself is
// stale. Verified by checking that the final attempt's args still carry
// --resume with the originally seeded session ID.
func TestRunChannelInitExhaustionDoesNotClearSession(t *testing.T) {
	orig := execCommand
	defer func() { execCommand = orig }()

	origBackoff := channelInitBackoff
	channelInitBackoff = 0
	defer func() { channelInitBackoff = origBackoff }()

	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	os.MkdirAll(ws, 0755)
	os.WriteFile(filepath.Join(ws, "task.md"), []byte("test prompt"), 0644)

	seededSessionID := "seeded-session-123"
	initFailedLine := `{"type":"system","subtype":"init","mcp_servers":[{"name":"plugin:blackpaw-telegram:blackpaw-telegram","status":"failed"}]}`

	var allArgs [][]string
	execCommand = func(name string, args ...string) *exec.Cmd {
		allArgs = append(allArgs, append([]string(nil), args...))
		return exec.Command("sh", "-c", "echo '"+initFailedLine+"'; sleep 5")
	}

	cfg := &config.Config{
		HomePath: dir,
		Defaults: config.DefaultsConfig{Model: "sonnet", MaxTurns: 15},
		Tasks: map[string]config.TaskConfig{
			"mytask": {
				PromptFile: "task.md",
				Schedule:   "0 * * * *",
				Enabled:    true,
				Retries:    1, // maxAttempts = 2, so a real (non-channel-init) retry occurs
				Channels:   []string{"plugin:blackpaw-telegram@blackpaw-studio/claude-plugins"},
			},
		},
	}

	sessions := session.NewStore(dir)
	if err := sessions.Set("task:mytask", seededSessionID); err != nil {
		t.Fatalf("seeding session: %v", err)
	}

	err := Run(cfg, "mytask", sessions, leomcp.Server{})
	if err == nil {
		t.Fatal("Run(, leomcp.Server{}) should return an error when channel MCP init keeps failing")
	}

	// 1 initial + maxChannelInitAttempts channel-init retries (all attempt 1)
	// + 1 more attempt (attempt 2, consuming the task's own retry budget).
	wantInvocations := 1 + maxChannelInitAttempts + 1
	if len(allArgs) != wantInvocations {
		t.Fatalf("invocations = %d, want %d", len(allArgs), wantInvocations)
	}

	last := strings.Join(allArgs[len(allArgs)-1], " ")
	if !strings.Contains(last, "--resume "+seededSessionID) {
		t.Errorf("final attempt should still --resume the original session (channel-init failure isn't a session problem); args=%v", last)
	}
}

// TestRunInterruptStopsImmediatelyWithoutRetryOrNotify is the regression test
// for finding 1 (IMPORTANT): before this fix, a forwarded Ctrl-C
// (SIGINT/SIGTERM) killed the child, but Run's retry loop couldn't tell that
// apart from an ordinary failure — it cleared the session, respawned claude
// for any remaining retries, recorded history.ReasonFailure, and fired a
// notify-on-fail child, all *after* the user had already asked the task to
// stop.
//
// This drives Run(, leomcp.Server{}) end-to-end (not just executeCommand) with a fake child
// that sleeps and traps nothing, so the only thing that can end it is the
// forwarded signal. The real test process is never signaled — signalNotifyFn
// is faked to hand back the channel executeCommand registers, and the test
// pushes a synthetic os.Signal into that channel directly.
func TestRunInterruptStopsImmediatelyWithoutRetryOrNotify(t *testing.T) {
	cards := stubFailureCards(t, nil)
	origExec := execCommand
	defer func() { execCommand = origExec }()

	origNotify := signalNotifyFn
	defer func() { signalNotifyFn = origNotify }()

	// Captures the channel executeCommand registers via signalNotifyFn, so
	// the test can push a fake signal into it once Run(, leomcp.Server{}) is underway.
	//
	// Buffered well beyond the one registration this test expects: the stub
	// runs inside executeCommand *before* cmd.Wait(), so if a regression ever
	// caused an extra spawn, a tight buffer would block there and strand Run(, leomcp.Server{})
	// entirely — turning a clear "invocations = 2, want 1" failure into an
	// opaque timeout that says nothing about the actual defect.
	registered := make(chan chan<- os.Signal, 8)
	signalNotifyFn = func(c chan<- os.Signal, sig ...os.Signal) {
		registered <- c
	}

	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	os.MkdirAll(ws, 0755)
	os.WriteFile(filepath.Join(ws, "task.md"), []byte("test prompt"), 0644)

	var invocations int
	execCommand = func(name string, args ...string) *exec.Cmd {
		invocations++
		// Traps nothing; the only thing that can end this is a forwarded
		// signal killing the process group.
		return exec.Command("sh", "-c", "sleep 30")
	}

	seededSessionID := "seeded-session-interrupt"
	sessions := session.NewStore(dir)
	if err := sessions.Set("task:mytask", seededSessionID); err != nil {
		t.Fatalf("seeding session: %v", err)
	}

	cfg := &config.Config{
		HomePath: dir,
		Defaults: config.DefaultsConfig{Model: "sonnet", MaxTurns: 15},
		Tasks: map[string]config.TaskConfig{
			"mytask": {
				PromptFile:   "task.md",
				Schedule:     "0 * * * *",
				Enabled:      true,
				Retries:      2, // plenty of retry budget the interrupt must preempt
				NotifyOnFail: true,
				Channels:     []string{"plugin:blackpaw-telegram@blackpaw-studio/claude-plugins"},
			},
		},
	}

	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- Run(cfg, "mytask", sessions, leomcp.Server{})
	}()

	var sigCh chan<- os.Signal
	select {
	case sigCh = <-registered:
	case <-time.After(5 * time.Second):
		t.Fatal("signalNotifyFn was never invoked — executeCommand did not register a signal handler")
	}
	sigCh <- syscall.SIGINT

	var runErr error
	select {
	case runErr = <-runErrCh:
	case <-time.After(10 * time.Second):
		t.Fatal("Run(, leomcp.Server{}) did not return after the interrupt — retry loop likely did not break immediately")
	}

	if runErr == nil {
		t.Fatal("expected Run(, leomcp.Server{}) to return an error after an interrupt")
	}
	if !strings.Contains(runErr.Error(), "interrupted") {
		t.Errorf("expected error to mention interruption, got: %v", runErr)
	}

	if invocations != 1 {
		t.Errorf("invocations = %d, want 1 (no retry after interrupt)", invocations)
	}
	if len(*cards) != 0 {
		t.Errorf("an interrupted run posted %d failure cards, want 0", len(*cards))
	}

	hist := history.NewStore(cfg.HomePath)
	entry := hist.Get("mytask")
	if entry == nil {
		t.Fatal("expected a history entry")
	}
	if entry.Reason != history.ReasonInterrupted {
		t.Errorf("history reason = %q, want %q", entry.Reason, history.ReasonInterrupted)
	}

	sid, _, err := sessions.Get("task:mytask")
	if err != nil {
		t.Fatalf("reading session store: %v", err)
	}
	if sid != seededSessionID {
		t.Errorf("session store should be untouched by an interrupt; got %q, want %q", sid, seededSessionID)
	}
}

// TestRunPrereqCheckFailsFast verifies Run(, leomcp.Server{}) fails immediately with the
// documented message — and never invokes execCommand — when the resolved
// harness's binary isn't on PATH.
func TestRunPrereqCheckFailsFast(t *testing.T) {
	origLook := lookPathFn
	defer func() { lookPathFn = origLook }()
	origExec := execCommand
	defer func() { execCommand = origExec }()

	var execCalled bool
	execCommand = func(name string, args ...string) *exec.Cmd {
		execCalled = true
		return exec.Command("true")
	}
	lookPathFn = func(file string) (string, error) {
		return "", fmt.Errorf(`exec: %q: executable file not found in $PATH`, file)
	}

	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	os.MkdirAll(ws, 0755)
	os.WriteFile(filepath.Join(ws, "task.md"), []byte("test prompt"), 0644)

	cfg := &config.Config{
		HomePath: dir,
		Defaults: config.DefaultsConfig{Model: "sonnet", MaxTurns: 15},
		Tasks: map[string]config.TaskConfig{
			"mytask": {PromptFile: "task.md", Schedule: "0 * * * *", Enabled: true},
		},
	}

	err := Run(cfg, "mytask", nil, leomcp.Server{})
	if err == nil {
		t.Fatal("expected error when harness binary is not on PATH")
	}
	if !errors.Is(err, claudeharness.ErrNotFound) {
		t.Errorf("error = %v, want claudeharness.ErrNotFound", err)
	}
	wantMsg := `task "mytask": claude CLI not found; install it from https://claude.com/claude-code`
	if err.Error() != wantMsg {
		t.Errorf("error = %q, want %q", err.Error(), wantMsg)
	}
	if execCalled {
		t.Error("execCommand should never be invoked when the prereq check fails")
	}
}

// TestRunHarnessReportedErrorWithExitZero verifies the exit-0-with-IsError
// failure mode (note 4): opencode has known exit-0-on-error bugs, so a
// harness reporting a fatal "error" event while the process itself exits 0
// must still fail the attempt and record history as a failure.
func TestRunHarnessReportedErrorWithExitZero(t *testing.T) {
	orig := execCommand
	defer func() { execCommand = orig }()

	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	os.MkdirAll(ws, 0755)
	os.WriteFile(filepath.Join(ws, "task.md"), []byte("test prompt"), 0644)

	errorLine := `{"type":"error","sessionID":"sess-1","error":{"name":"ProviderAuthError","data":{"message":"missing API key"}}}`

	execCommand = func(name string, args ...string) *exec.Cmd {
		return exec.Command("sh", "-c", "echo '"+errorLine+"'; exit 0")
	}

	cfg := &config.Config{
		HomePath: dir,
		Defaults: config.DefaultsConfig{Harness: "opencode"},
		Tasks: map[string]config.TaskConfig{
			"mytask": {PromptFile: "task.md", Schedule: "0 * * * *", Enabled: true},
		},
	}

	sessions := session.NewStore(dir)

	err := Run(cfg, "mytask", sessions, leomcp.Server{})
	if err == nil {
		t.Fatal("Run(, leomcp.Server{}) should return an error when the harness reports a fatal error despite exit 0")
	}
	if !strings.Contains(err.Error(), "harness reported error:") {
		t.Errorf("error = %q, want to contain 'harness reported error:'", err.Error())
	}
	if !strings.Contains(err.Error(), "missing API key") {
		t.Errorf("error = %q, want to contain the harness's own error message", err.Error())
	}

	hist := history.NewStore(cfg.HomePath)
	entry := hist.Get("mytask")
	if entry == nil {
		t.Fatal("expected a history entry")
	}
	if entry.Reason != history.ReasonFailure {
		t.Errorf("history reason = %q, want %q", entry.Reason, history.ReasonFailure)
	}

	// Session persistence is deliberately unchanged for the exit-0-with-
	// IsError case: the attempt's non-empty SessionID is still persisted,
	// exactly like any other failed (nonzero-exit, non-interrupted) attempt.
	gotSessionID, ok, getErr := sessions.Get("task:mytask")
	if getErr != nil {
		t.Fatalf("sessions.Get: %v", getErr)
	}
	if !ok {
		t.Fatal("expected session ID to be persisted despite the IsError failure")
	}
	if gotSessionID != "sess-1" {
		t.Errorf("stored session ID = %q, want %q", gotSessionID, "sess-1")
	}
}

// TestRunCodexStaleThreadRetryClearsSession is the codex analogue of
// TestRunStaleSessionFallbackRealWorldOutput: codex's stale-thread-resume
// failure says "thread", never "session" ("thread/resume failed: no rollout
// found for thread id x (code -32600)"), so isSessionError's "no rollout
// found" pattern (note 3) must catch it, the runner must clear the stale
// session and retry without a resume token in the same attempt, and persist
// the fresh thread id from the successful retry.
func TestRunCodexStaleThreadRetryClearsSession(t *testing.T) {
	orig := execCommand
	defer func() { execCommand = orig }()

	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	os.MkdirAll(ws, 0755)
	os.WriteFile(filepath.Join(ws, "task.md"), []byte("test prompt"), 0644)

	staleThreadID := "tid-stale-111"
	staleOutput := "Error: thread/resume: thread/resume failed: no rollout found for thread id " + staleThreadID + " (code -32600)\n"
	freshOutput := `{"type":"thread.started","thread_id":"tid-fresh-999"}` + "\n" +
		`{"type":"item.completed","item":{"type":"agent_message","text":"done"}}` + "\n"

	staleFile := filepath.Join(dir, "stale.out")
	freshFile := filepath.Join(dir, "fresh.out")
	os.WriteFile(staleFile, []byte(staleOutput), 0644)
	os.WriteFile(freshFile, []byte(freshOutput), 0644)

	var allArgs [][]string
	execCommand = func(name string, args ...string) *exec.Cmd {
		allArgs = append(allArgs, append([]string(nil), args...))
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "resume") {
			return exec.Command("sh", "-c", "cat "+staleFile+" 1>&2; exit 1")
		}
		return exec.Command("sh", "-c", "cat "+freshFile)
	}

	cfg := &config.Config{
		HomePath: dir,
		Defaults: config.DefaultsConfig{Harness: "codex"},
		Tasks: map[string]config.TaskConfig{
			"mytask": {PromptFile: "task.md", Schedule: "0 * * * *", Enabled: true},
		},
	}

	sessions := session.NewStore(dir)
	if err := sessions.Set("task:mytask", staleThreadID); err != nil {
		t.Fatalf("seeding stale session: %v", err)
	}

	err := Run(cfg, "mytask", sessions, leomcp.Server{})
	if err != nil {
		t.Fatalf("Run(, leomcp.Server{}) should succeed after the in-place stale-thread retry, got: %v", err)
	}
	if len(allArgs) != 2 {
		t.Fatalf("expected 2 exec invocations (resume + fresh retry), got %d", len(allArgs))
	}
	if strings.Contains(strings.Join(allArgs[1], " "), "resume") {
		t.Errorf("retry attempt should not carry a resume token; args=%v", allArgs[1])
	}

	newSID, _, getErr := sessions.Get("task:mytask")
	if getErr != nil {
		t.Fatalf("reading session after run: %v", getErr)
	}
	if newSID != "tid-fresh-999" {
		t.Errorf("stored session id = %q, want %q", newSID, "tid-fresh-999")
	}
}

// TestRunCodexPersistsThreadID verifies that a successful codex task run
// stores the thread_id from the codex exec --json stream in the session
// store, exercising ParseEvents/session persistence through the harness
// abstraction rather than claude's stream-json shape.
func TestRunCodexPersistsThreadID(t *testing.T) {
	orig := execCommand
	defer func() { execCommand = orig }()

	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	os.MkdirAll(ws, 0755)
	os.WriteFile(filepath.Join(ws, "task.md"), []byte("test prompt"), 0644)

	stream := `{"type":"thread.started","thread_id":"tid-abc-123"}` + "\n" +
		`{"type":"item.completed","item":{"type":"agent_message","text":"done"}}` + "\n"

	execCommand = func(name string, args ...string) *exec.Cmd {
		return exec.Command("echo", stream)
	}

	cfg := &config.Config{
		HomePath: dir,
		Defaults: config.DefaultsConfig{Harness: "codex"},
		Tasks: map[string]config.TaskConfig{
			"mytask": {PromptFile: "task.md", Schedule: "0 * * * *", Enabled: true},
		},
	}

	sessions := session.NewStore(dir)
	if err := Run(cfg, "mytask", sessions, leomcp.Server{}); err != nil {
		t.Fatalf("Run(, leomcp.Server{}) error: %v", err)
	}

	sid, _, err := sessions.Get("task:mytask")
	if err != nil {
		t.Fatalf("reading session store: %v", err)
	}
	if sid != "tid-abc-123" {
		t.Errorf("stored session id = %q, want %q", sid, "tid-abc-123")
	}
}

// TestLeoMCPEnvUsesAgentToken guards the token split: a oneshot task runs the
// same MCP server and the same channel plugins an agent does, so it must get
// the narrow agent token — never the operator's api.token, which /login
// accepts and which reaches the config editor.
func TestLeoMCPEnvUsesAgentToken(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{HomePath: dir, Web: config.WebConfig{Enabled: true, Port: 9999}}
	if err := os.MkdirAll(cfg.StatePath(), 0750); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}
	const operatorToken = "operator-token-must-not-leak"
	if err := os.WriteFile(filepath.Join(cfg.StatePath(), "api.token"), []byte(operatorToken+"\n"), 0600); err != nil {
		t.Fatalf("writing api.token: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cfg.StatePath(), "agent.token"), []byte("agent-token\n"), 0600); err != nil {
		t.Fatalf("writing agent.token: %v", err)
	}

	env := leoMCPEnv(cfg, "mytask", "")

	if env["LEO_API_TOKEN"] == operatorToken {
		t.Error("task env carries the operator token; it must carry the agent token")
	}
	if env["LEO_API_TOKEN"] != "agent-token" {
		t.Errorf("LEO_API_TOKEN = %q, want the agent token", env["LEO_API_TOKEN"])
	}
}

// TestRunTaskNamedEnvironmentsLayerBelowLiteralEnv verifies a task runs under
// its named environments (merged left to right) with the literal env: map
// winning over them, asserted on the spawned process's real environment.
func TestRunTaskNamedEnvironmentsLayerBelowLiteralEnv(t *testing.T) {
	orig := execCommand
	defer func() { execCommand = orig }()

	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	os.MkdirAll(ws, 0755)
	os.WriteFile(filepath.Join(ws, "task.md"), []byte("test prompt"), 0644)
	acct := filepath.Join(dir, "acct-b")

	cfg := &config.Config{
		HomePath: dir,
		Defaults: config.DefaultsConfig{Model: "sonnet", MaxTurns: 15},
		Environments: map[string]config.EnvMap{
			"base":   config.LiteralEnv(map[string]string{"FROM_BASE": "1", "CONTESTED": "base"}),
			"acct-b": config.LiteralEnv(map[string]string{"CLAUDE_CONFIG_DIR": acct, "CONTESTED": "acct-b"}),
		},
		Tasks: map[string]config.TaskConfig{
			"mytask": {
				PromptFile: "task.md", Schedule: "0 * * * *", Enabled: true,
				Environments: []string{"base", "acct-b"},
				Env:          config.LiteralEnv(map[string]string{"LITERAL_WINS": "literal"}),
			},
		},
	}
	os.MkdirAll(cfg.StatePath(), 0750)
	execCommand = func(name string, args ...string) *exec.Cmd { return exec.Command("sh", "-c", "env") }

	if err := Run(cfg, "mytask", nil, leomcp.Server{}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	logFiles, _ := filepath.Glob(filepath.Join(dir, "state", "logs", "mytask-*.log"))
	if len(logFiles) == 0 {
		t.Fatal("no log files found")
	}
	logData, _ := os.ReadFile(logFiles[0])
	got := string(logData)
	for _, want := range []string{"CLAUDE_CONFIG_DIR=" + acct, "FROM_BASE=1", "CONTESTED=acct-b", "LITERAL_WINS=literal"} {
		if !strings.Contains(got, want) {
			t.Errorf("spawned env missing %q:\n%s", want, got)
		}
	}
}

// TestRunWithExpandsTaskEnvAndFailsOnUnsetVariable verifies variables in a
// task's env are expanded at launch, and that an unset one aborts the run
// before the harness starts.
func TestRunWithExpandsTaskEnvAndFailsOnUnsetVariable(t *testing.T) {
	orig := execCommand
	defer func() { execCommand = orig }()

	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	os.MkdirAll(ws, 0755)
	os.WriteFile(filepath.Join(ws, "task.md"), []byte("test prompt"), 0644)
	cfg := &config.Config{
		HomePath: dir,
		Defaults: config.DefaultsConfig{Model: "sonnet", MaxTurns: 15},
		Environments: map[string]config.EnvMap{
			"b": config.LiteralEnv(map[string]string{"CLAUDE_CONFIG_DIR": "${ACCT_ROOT}/.claude-b"}),
		},
		Tasks: map[string]config.TaskConfig{
			"mytask": {PromptFile: "task.md", Schedule: "0 * * * *", Enabled: true, Environments: []string{"b"}},
		},
	}
	os.MkdirAll(cfg.StatePath(), 0750)
	launched := false
	execCommand = func(name string, args ...string) *exec.Cmd {
		launched = true
		return exec.Command("sh", "-c", "env")
	}

	unset := config.Expander{Lookup: func(string) (string, bool) { return "", false }}
	err := RunWith(cfg, "mytask", nil, leomcp.Server{}, unset)
	if err == nil || !strings.Contains(err.Error(), "$ACCT_ROOT") || !strings.Contains(err.Error(), "CLAUDE_CONFIG_DIR") {
		t.Fatalf("err = %v, want unset $ACCT_ROOT naming CLAUDE_CONFIG_DIR", err)
	}
	if launched {
		t.Fatal("harness launched despite unset variable")
	}

	set := config.Expander{Lookup: func(k string) (string, bool) { return "/acct", k == "ACCT_ROOT" }}
	if err := RunWith(cfg, "mytask", nil, leomcp.Server{}, set); err != nil {
		t.Fatal(err)
	}
	logFiles, _ := filepath.Glob(filepath.Join(dir, "state", "logs", "mytask-*.log"))
	if len(logFiles) == 0 {
		t.Fatal("no log files found")
	}
	data, _ := os.ReadFile(logFiles[0])
	if !strings.Contains(string(data), "CLAUDE_CONFIG_DIR=/acct/.claude-b") {
		t.Errorf("log missing expanded env:\n%s", data)
	}
}

func TestBuildArgsMCPServersIsIgnoredWithNotice(t *testing.T) {
	cfg := makeTestConfig(t.TempDir(), false)
	plain := config.TaskConfig{HarnessOptions: map[string]any{"mcp": "none"}}
	withServers := config.TaskConfig{HarnessOptions: map[string]any{"mcp": "none", "mcp_servers": []any{"chrome"}}}
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	want, _ := buildArgs(cfg, plain, "mytask", "p", "", nil, nil, leomcp.Server{})
	if strings.Contains(logs.String(), "mcp_servers") {
		t.Fatalf("no list, no notice: %q", logs.String())
	}
	got, _ := buildArgs(cfg, withServers, "mytask", "p", "", nil, nil, leomcp.Server{})

	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("mcp_servers changed task argv:\n got %q\nwant %q", got, want)
	}
	if !strings.Contains(logs.String(), "[task:mytask] mcp_servers applies to dispatches only; ignored") {
		t.Fatalf("log = %q", logs.String())
	}
}
