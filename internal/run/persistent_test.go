package run

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/agentstore"
	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/daemon"
	"github.com/blackpaw-studio/leo/internal/harness"
	"github.com/blackpaw-studio/leo/internal/history"
	"github.com/blackpaw-studio/leo/internal/leomcp"
	"github.com/blackpaw-studio/leo/internal/observe"
	"github.com/blackpaw-studio/leo/internal/session"
)

func TestWrapPromptWithMarkerAndFooter(t *testing.T) {
	out := wrapPromptForPersistent("abcdef0123456789abcdef0123456789", "hello", []string{"plugin:slack@official", "plugin:tg@official"})
	if !strings.Contains(out, "<!-- leo:invocation=abcdef0123456789abcdef0123456789 -->") {
		t.Fatalf("missing marker:\n%s", out)
	}
	if !strings.Contains(out, "hello") {
		t.Fatalf("missing body")
	}
	if !strings.Contains(out, "plugin:slack@official, plugin:tg@official") {
		t.Fatalf("missing channel footer")
	}
}

func TestWrapPromptOmitsFooterWhenNoChannels(t *testing.T) {
	out := wrapPromptForPersistent("abcdef0123456789abcdef0123456789", "hello", nil)
	if strings.Contains(out, "deliver your final reply") {
		t.Fatalf("expected no delivery footer when channels empty:\n%s", out)
	}
	if !strings.Contains(out, "<!-- leo:invocation=") {
		t.Fatalf("marker should still be present")
	}
}

// TestPromptForPersistentNonClaudeIsBare verifies that a non-claude
// persistent task enqueues the bare assembled prompt body — no leo
// invocation marker — since completion for those harnesses arrives
// synchronously via the driver's Result, not an async Stop-hook Report that
// needs the marker to correlate.
func TestPromptForPersistentNonClaudeIsBare(t *testing.T) {
	cfg := &config.Config{Defaults: config.DefaultsConfig{Harness: "codex"}}
	task := config.TaskConfig{Runtime: "persistent"}
	out := promptForPersistent(cfg.TaskHarness(task), task, "abcdef0123456789abcdef0123456789", "hello")
	if out != "hello" {
		t.Fatalf("expected bare prompt %q, got %q", "hello", out)
	}
	if strings.Contains(out, "leo:invocation=") {
		t.Fatalf("marker must be absent for non-claude persistent tasks: %q", out)
	}
}

// TestPromptForPersistentOpencodeIsBare mirrors the codex case for opencode.
func TestPromptForPersistentOpencodeIsBare(t *testing.T) {
	cfg := &config.Config{}
	task := config.TaskConfig{Runtime: "persistent", Harness: "opencode"}
	out := promptForPersistent(cfg.TaskHarness(task), task, "abcdef0123456789abcdef0123456789", "do the thing")
	if out != "do the thing" {
		t.Fatalf("expected bare prompt, got %q", out)
	}
	if strings.Contains(out, "leo:invocation=") {
		t.Fatalf("marker must be absent for opencode persistent tasks: %q", out)
	}
}

// TestPromptForPersistentClaudeKeepsWrap verifies claude tasks (explicit or
// via the default harness) keep the marker+footer wrap byte-identical to
// wrapPromptForPersistent.
func TestPromptForPersistentClaudeKeepsWrap(t *testing.T) {
	cfg := &config.Config{}
	task := config.TaskConfig{Runtime: "persistent", Channels: []string{"plugin:slack@official"}}
	out := promptForPersistent(cfg.TaskHarness(task), task, "abcdef0123456789abcdef0123456789", "hello")
	want := wrapPromptForPersistent("abcdef0123456789abcdef0123456789", "hello", task.Channels)
	if out != want {
		t.Fatalf("promptForPersistent(claude) = %q, want %q", out, want)
	}
	if !strings.Contains(out, "<!-- leo:invocation=abcdef0123456789abcdef0123456789 -->") {
		t.Fatalf("expected marker for claude: %q", out)
	}
}

func TestRunPersistentDispatchSelected(t *testing.T) {
	called := false
	orig := persistentImpl
	defer func() { persistentImpl = orig }()
	persistentImpl = func(cfg *config.Config, taskName string) error {
		called = true
		return nil
	}
	cfg := &config.Config{
		Tasks: map[string]config.TaskConfig{
			"t1": {Runtime: "persistent", PromptFile: "_", Workspace: "/tmp"},
		},
	}
	_ = Run(cfg, "t1", nil, leomcp.Server{})
	if !called {
		t.Fatalf("expected runPersistent dispatch")
	}
}

func TestPersistentFailureEnqueuesFollowUpWhenNotifyOnFail(t *testing.T) {
	// Capture follow-up enqueues via the seam.
	var followUpPrompts []string
	var followUpChannels [][]string
	orig := enqueueFollowUp
	defer func() { enqueueFollowUp = orig }()
	enqueueFollowUp = func(ctx context.Context, homePath string, req daemon.EnqueueRequest) {
		followUpPrompts = append(followUpPrompts, req.Prompt)
		followUpChannels = append(followUpChannels, req.Channels)
	}

	cfg := &config.Config{
		HomePath: t.TempDir(),
		Tasks: map[string]config.TaskConfig{
			"t1": {
				Runtime:      "persistent",
				Channels:     []string{"plugin:slack@official"},
				NotifyOnFail: true,
			},
		},
	}
	handlePersistentFailure(cfg, "t1", "test-failure-reason", "run-1", time.Now(), runMeta{})

	if len(followUpPrompts) != 1 {
		t.Fatalf("expected 1 follow-up enqueue, got %d", len(followUpPrompts))
	}
	if !strings.Contains(followUpPrompts[0], "test-failure-reason") {
		t.Fatalf("follow-up prompt missing reason:\n%s", followUpPrompts[0])
	}
	if !strings.Contains(followUpPrompts[0], "plugin:slack@official") {
		t.Fatalf("follow-up prompt missing channels footer:\n%s", followUpPrompts[0])
	}
	if len(followUpChannels[0]) != 1 || followUpChannels[0][0] != "plugin:slack@official" {
		t.Fatalf("follow-up channels wrong: %v", followUpChannels[0])
	}
}

func TestPersistentFailureDoesNotNotifyWithoutFlag(t *testing.T) {
	var called bool
	orig := enqueueFollowUp
	defer func() { enqueueFollowUp = orig }()
	enqueueFollowUp = func(ctx context.Context, homePath string, req daemon.EnqueueRequest) {
		called = true
	}
	cfg := &config.Config{
		HomePath: t.TempDir(),
		Tasks: map[string]config.TaskConfig{
			"t1": {
				Runtime:      "persistent",
				Channels:     []string{"plugin:slack@official"},
				NotifyOnFail: false,
			},
		},
	}
	handlePersistentFailure(cfg, "t1", "reason", "run-1", time.Now(), runMeta{})
	if called {
		t.Fatalf("expected no follow-up when NotifyOnFail is false")
	}
}

func TestPersistentFailureDoesNotNotifyWithoutChannels(t *testing.T) {
	var called bool
	orig := enqueueFollowUp
	defer func() { enqueueFollowUp = orig }()
	enqueueFollowUp = func(ctx context.Context, homePath string, req daemon.EnqueueRequest) {
		called = true
	}
	cfg := &config.Config{
		HomePath: t.TempDir(),
		Tasks: map[string]config.TaskConfig{
			"t1": {
				Runtime:      "persistent",
				NotifyOnFail: true,
				// no channels
			},
		},
	}
	handlePersistentFailure(cfg, "t1", "reason", "run-1", time.Now(), runMeta{})
	if called {
		t.Fatalf("expected no follow-up when channels are empty")
	}
}

// --- resolveDeliveryTarget: every persistent task resolves to an agent
// target (explicit via `template:`, or implicit/synthesized from the task
// itself). ---

func TestResolveDeliveryTargetTemplateTaskUsesAgentEnsurePath(t *testing.T) {
	cfg := &config.Config{
		Tasks: map[string]config.TaskConfig{
			"nightly": {Runtime: "persistent", Template: "worker"},
		},
		Templates: map[string]config.TemplateConfig{
			"worker": {Workspace: "/tmp/worker-ws", Model: "sonnet"},
		},
	}

	target, err := resolveDeliveryTarget(cfg, "nightly")
	if err != nil {
		t.Fatalf("resolveDeliveryTarget: %v", err)
	}
	if target.queueKey != "worker" {
		t.Errorf("queueKey = %q, want %q", target.queueKey, "worker")
	}
	if target.tmux != "leo-worker" {
		t.Errorf("tmux = %q, want %q", target.tmux, "leo-worker")
	}
	if target.ensure == nil {
		t.Fatalf("expected non-nil ensure spec")
	}
	if target.ensure.Name != "worker" {
		t.Errorf("ensure.Name = %q, want %q", target.ensure.Name, "worker")
	}
	if target.ensure.TemplateName != "worker" {
		t.Errorf("ensure.TemplateName = %q, want %q", target.ensure.TemplateName, "worker")
	}
	if target.ensure.Implicit {
		t.Errorf("expected Implicit=false for an explicit template: task")
	}
	if target.ensure.Template.Workspace != "/tmp/worker-ws" {
		t.Errorf("ensure.Template.Workspace = %q, want %q", target.ensure.Template.Workspace, "/tmp/worker-ws")
	}
}

func TestResolveDeliveryTargetImplicitTaskSynthesizesTemplate(t *testing.T) {
	cfg := &config.Config{
		Tasks: map[string]config.TaskConfig{
			"digest": {Runtime: "persistent", Workspace: "/tmp/digest-ws", Model: "opus"},
		},
	}

	target, err := resolveDeliveryTarget(cfg, "digest")
	if err != nil {
		t.Fatalf("resolveDeliveryTarget: %v", err)
	}
	if target.queueKey != "digest" {
		t.Errorf("queueKey = %q, want %q", target.queueKey, "digest")
	}
	if target.tmux != "leo-digest" {
		t.Errorf("tmux = %q, want %q", target.tmux, "leo-digest")
	}
	if target.ensure == nil {
		t.Fatalf("expected non-nil ensure spec")
	}
	if !target.ensure.Implicit {
		t.Errorf("expected Implicit=true for a task with no template:")
	}
	if target.ensure.Template.Workspace != "/tmp/digest-ws" {
		t.Errorf("ensure.Template.Workspace = %q, want %q", target.ensure.Template.Workspace, "/tmp/digest-ws")
	}
}

// shortTempDir returns a short-path temp dir under /tmp (unlike t.TempDir(),
// which nests under the test name and can exceed the ~104-char Unix socket
// path limit on macOS once daemon.SockPath appends "state/leo.sock").
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "leo-rt-*")
	if err != nil {
		t.Fatalf("creating temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// fakeEnsurer adapts a func to daemon.AgentEnsurer for tests.
type fakeEnsurer func(ctx context.Context, spec daemon.EnsureSpec) error

func (f fakeEnsurer) Ensure(ctx context.Context, spec daemon.EnsureSpec) error { return f(ctx, spec) }

// newTestDaemon starts a real daemon.Server on a temp Unix socket under
// cfg.HomePath/state/leo.sock (the path daemon.EnqueueTask/AwaitTask dial),
// wired with a synchronous fake injector (returns a *harness.Result
// immediately, so the pump completes without an async Report/timeout) and
// the given ensurer. Returns the server for Shutdown.
func newTestDaemon(t *testing.T, homePath string, ensurer daemon.AgentEnsurer) *daemon.Server {
	t.Helper()
	stateDir := filepath.Join(homePath, "state")
	if err := os.MkdirAll(stateDir, 0750); err != nil {
		t.Fatalf("creating state dir: %v", err)
	}
	srv := daemon.New(daemon.SockPath(homePath), filepath.Join(homePath, "leo.yaml"), nil)
	srv.SetInjector(func(ctx context.Context, tmuxSession, prompt string) (*harness.Result, error) {
		return &harness.Result{SessionID: "sid-123", Text: "done"}, nil
	})
	if ensurer != nil {
		srv.SetEnsurer(ensurer)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("starting daemon: %v", err)
	}
	t.Cleanup(func() { _ = srv.Shutdown() })
	return srv
}

// writePromptFile writes a minimal prompt file under workspace and returns
// its basename, ready to use as TaskConfig.PromptFile.
func writePromptFile(t *testing.T, workspace string) string {
	t.Helper()
	if err := os.MkdirAll(workspace, 0750); err != nil {
		t.Fatalf("creating workspace: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "prompt.md"), []byte("do the thing"), 0600); err != nil {
		t.Fatalf("writing prompt file: %v", err)
	}
	return "prompt.md"
}

// TestRunPersistentTemplateTaskEnqueuesWithAgentEnsure is the end-to-end
// counterpart to TestResolveDeliveryTargetTemplateTaskUsesAgentEnsurePath:
// a real runPersistent call against a real (in-process) daemon must invoke
// the wired AgentEnsurer with the resolved agent target before the fake
// injector completes the turn.
func TestRunPersistentTemplateTaskEnqueuesWithAgentEnsure(t *testing.T) {
	home := shortTempDir(t)
	ws := filepath.Join(home, "ws")
	promptFile := writePromptFile(t, ws)

	var calls []daemon.EnsureSpec
	newTestDaemon(t, home, fakeEnsurer(func(_ context.Context, spec daemon.EnsureSpec) error {
		calls = append(calls, spec)
		return nil
	}))

	cfg := &config.Config{
		HomePath: home,
		Tasks: map[string]config.TaskConfig{
			"nightly": {Runtime: "persistent", Workspace: ws, PromptFile: promptFile, Template: "worker"},
		},
		Templates: map[string]config.TemplateConfig{
			"worker": {Workspace: ws},
		},
	}

	if err := runPersistent(cfg, "nightly"); err != nil {
		t.Fatalf("runPersistent: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("expected 1 Ensure call, got %d: %+v", len(calls), calls)
	}
	if calls[0].Name != "worker" {
		t.Errorf("Ensure spec Name = %q, want %q", calls[0].Name, "worker")
	}
}

// TestRunPersistentAgentTaskPersistsSessionIDToAgentstore is the report-path
// counterpart to TestRunPersistentTemplateTaskEnqueuesWithAgentEnsure: once
// the (fake) daemon reports completion with a discovered session id, a
// persistent task's invocation must persist that id onto the agentstore
// record — NOT the generic "session:"+name key-value store.
func TestRunPersistentAgentTaskPersistsSessionIDToAgentstore(t *testing.T) {
	home := shortTempDir(t)
	ws := filepath.Join(home, "ws")
	promptFile := writePromptFile(t, ws)

	newTestDaemon(t, home, fakeEnsurer(func(context.Context, daemon.EnsureSpec) error { return nil }))

	// Simulate the ensurer's real-world side effect (agent.Manager.Spawn
	// persists a record before the tmux-TUI driver starts): pre-seed an
	// agentstore record for the target agent so the report-path Update finds
	// something to mutate.
	if err := agentstore.Save(home, agentstore.Record{Name: "worker", Workspace: ws}); err != nil {
		t.Fatalf("seeding agentstore: %v", err)
	}

	cfg := &config.Config{
		HomePath: home,
		Tasks: map[string]config.TaskConfig{
			"nightly": {Runtime: "persistent", Workspace: ws, PromptFile: promptFile, Template: "worker"},
		},
		Templates: map[string]config.TemplateConfig{
			"worker": {Workspace: ws},
		},
	}

	if err := runPersistent(cfg, "nightly"); err != nil {
		t.Fatalf("runPersistent: %v", err)
	}

	recs, err := agentstore.Load(agentstore.FilePath(home))
	if err != nil {
		t.Fatalf("loading agentstore: %v", err)
	}
	if got := recs["worker"].SessionID; got != "sid-123" {
		t.Errorf("agentstore SessionID = %q, want %q", got, "sid-123")
	}

	if _, found, err := session.NewStore(home).Get("session:worker"); err != nil {
		t.Fatalf("checking session store: %v", err)
	} else if found {
		t.Error("persistent task invocations must not write to the generic session store")
	}
}

// TestRunPersistentPublishesStartedThenSucceeded verifies that persistent
// task firings — dispatched through the daemon's session router rather than
// the oneshot claude -p path — are just as visible to the observability API:
// the same task_run_started/succeeded events Run(, leomcp.Server{}) publishes, carrying the
// resolved Workspace/Model/Harness for this firing.
func TestRunPersistentPublishesStartedThenSucceeded(t *testing.T) {
	home := shortTempDir(t)
	ws := filepath.Join(home, "ws")
	promptFile := writePromptFile(t, ws)
	newTestDaemon(t, home, fakeEnsurer(func(context.Context, daemon.EnsureSpec) error { return nil }))

	pub := &recordingPublisher{}
	SetPublisher(pub)
	t.Cleanup(func() { SetPublisher(nil) })

	cfg := &config.Config{
		HomePath: home,
		Defaults: config.DefaultsConfig{Model: "sonnet"},
		Tasks: map[string]config.TaskConfig{
			"nightly": {Runtime: "persistent", Workspace: ws, PromptFile: promptFile, Template: "worker"},
		},
		Templates: map[string]config.TemplateConfig{
			"worker": {Workspace: ws},
		},
	}

	if err := runPersistent(cfg, "nightly"); err != nil {
		t.Fatalf("runPersistent: %v", err)
	}

	if len(pub.events) != 2 {
		t.Fatalf("expected 2 events, got %d: %+v", len(pub.events), pub.events)
	}
	started, ok := pub.events[0].Payload.(*observe.TaskRunPayload)
	if !ok || pub.events[0].Type != observe.EventTaskRunStarted {
		t.Fatalf("expected first event to be EventTaskRunStarted, got %s (%T)", pub.events[0].Type, pub.events[0].Payload)
	}
	if started.Run.Task != "nightly" || started.Run.Status != observe.RunRunning {
		t.Fatalf("unexpected started payload: %+v", started.Run)
	}
	if started.Run.Model != "sonnet" {
		t.Fatalf("expected Model %q, got %q", "sonnet", started.Run.Model)
	}
	if started.Run.Workspace != ws {
		t.Fatalf("expected Workspace %q, got %q", ws, started.Run.Workspace)
	}

	succeeded, ok := pub.events[1].Payload.(*observe.TaskRunPayload)
	if !ok || pub.events[1].Type != observe.EventTaskRunSucceeded {
		t.Fatalf("expected second event to be EventTaskRunSucceeded, got %s (%T)", pub.events[1].Type, pub.events[1].Payload)
	}
	if succeeded.Run.ID != started.Run.ID {
		t.Fatalf("expected succeeded run ID %q to match started run ID %q", succeeded.Run.ID, started.Run.ID)
	}
	if succeeded.Run.EndedAt == nil || succeeded.Run.DurationMS == nil {
		t.Fatalf("expected EndedAt/DurationMS set on a finished persistent run: %+v", succeeded.Run)
	}
}

// TestRunPersistentPublishesFailedOnEnqueueRejection verifies the failure
// path — enqueue rejected before ever reaching the agent — still publishes a
// started/failed pair rather than leaving the API blind to a firing that
// never got to run.
func TestRunPersistentPublishesFailedOnEnqueueRejection(t *testing.T) {
	home := shortTempDir(t)
	ws := filepath.Join(home, "ws")
	promptFile := writePromptFile(t, ws)
	// No daemon started: EnqueueTask will fail to dial the socket, which
	// runPersistent treats as an enqueue error and routes into
	// handlePersistentFailure.

	pub := &recordingPublisher{}
	SetPublisher(pub)
	t.Cleanup(func() { SetPublisher(nil) })

	cfg := &config.Config{
		HomePath: home,
		Tasks: map[string]config.TaskConfig{
			"nightly": {Runtime: "persistent", Workspace: ws, PromptFile: promptFile, Template: "worker"},
		},
		Templates: map[string]config.TemplateConfig{
			"worker": {Workspace: ws},
		},
	}

	if err := runPersistent(cfg, "nightly"); err == nil {
		t.Fatal("expected runPersistent to return an error when enqueue fails")
	}

	if len(pub.events) != 2 {
		t.Fatalf("expected 2 events, got %d: %+v", len(pub.events), pub.events)
	}
	if pub.events[0].Type != observe.EventTaskRunStarted {
		t.Fatalf("expected first event EventTaskRunStarted, got %s", pub.events[0].Type)
	}
	failed, ok := pub.events[1].Payload.(*observe.TaskRunPayload)
	if !ok || pub.events[1].Type != observe.EventTaskRunFailed {
		t.Fatalf("expected EventTaskRunFailed, got %s (%T)", pub.events[1].Type, pub.events[1].Payload)
	}
	if failed.Run.Status != observe.RunFailed || failed.Run.Error == "" {
		t.Fatalf("expected a failed run with a non-empty error, got %+v", failed.Run)
	}
}

func TestNewInvocationID16IsHex32(t *testing.T) {
	for i := 0; i < 5; i++ {
		id := newInvocationID16()
		if len(id) != 32 {
			t.Fatalf("expected 32 hex chars, got %d (%q)", len(id), id)
		}
		for _, ch := range id {
			isHex := (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')
			if !isHex {
				t.Fatalf("non-hex char in id: %q", id)
			}
		}
	}
}

// While a persistent task's turn runs, the daemon knows its task and run
// id, so the agent's chat tools can file their output as that run's card.
func TestRunPersistentCarriesItsRunToTheDaemon(t *testing.T) {
	home := shortTempDir(t)
	ws := filepath.Join(home, "ws")
	promptFile := writePromptFile(t, ws)
	srv := newTestDaemon(t, home, fakeEnsurer(func(context.Context, daemon.EnsureSpec) error { return nil }))
	type run struct {
		task, id string
		ok       bool
	}
	seen := make(chan run, 1)
	srv.SetInjector(func(context.Context, string, string) (*harness.Result, error) {
		task, id, ok := srv.TaskRun("worker")
		seen <- run{task, id, ok}
		return &harness.Result{SessionID: "sid-123", Text: "done"}, nil
	})
	pub := &recordingPublisher{}
	SetPublisher(pub)
	t.Cleanup(func() { SetPublisher(nil) })
	cfg := &config.Config{
		HomePath:  home,
		Tasks:     map[string]config.TaskConfig{"nightly": {Runtime: "persistent", Workspace: ws, PromptFile: promptFile, Template: "worker"}},
		Templates: map[string]config.TemplateConfig{"worker": {Workspace: ws}},
	}
	if err := runPersistent(cfg, "nightly"); err != nil {
		t.Fatalf("runPersistent: %v", err)
	}
	got := <-seen
	started := pub.events[0].Payload.(*observe.TaskRunPayload)
	if !got.ok || got.task != "nightly" || got.id == "" || got.id != started.Run.ID {
		t.Fatalf("in-flight run = %+v, want nightly/%s", got, started.Run.ID)
	}
	if _, _, ok := srv.TaskRun("worker"); ok {
		t.Fatal("a finished run is no longer in flight")
	}
}

// TestRunPersistentRecordsSuccessPerHarness pins that a completed
// persistent turn on a non-claude harness is recorded as a success with no
// failure notice, whatever completed it on the daemon side (B-003: codex
// and opencode runs used to time out and record a failure).
func TestRunPersistentRecordsSuccessPerHarness(t *testing.T) {
	for _, tc := range []struct{ harness, model string }{
		{"codex", "gpt-5.6-luna"},
		{"opencode", "lmstudio/qwen/qwen3.6-35b-a3b"},
	} {
		t.Run(tc.harness, func(t *testing.T) {
			home := shortTempDir(t)
			ws := filepath.Join(home, "ws")
			promptFile := writePromptFile(t, ws)
			newTestDaemon(t, home, fakeEnsurer(func(context.Context, daemon.EnsureSpec) error { return nil }))
			prev := enqueueFollowUp
			t.Cleanup(func() { enqueueFollowUp = prev })
			var followUps int
			enqueueFollowUp = func(context.Context, string, daemon.EnqueueRequest) { followUps++ }

			cfg := &config.Config{
				HomePath: home,
				Tasks: map[string]config.TaskConfig{
					"nightly": {Runtime: "persistent", Workspace: ws, PromptFile: promptFile, Template: "worker",
						Harness: tc.harness, Model: tc.model, NotifyOnFail: true},
				},
				Templates: map[string]config.TemplateConfig{
					"worker": {Workspace: ws, Harness: tc.harness, Model: tc.model},
				},
			}

			if err := runPersistent(cfg, "nightly"); err != nil {
				t.Fatalf("runPersistent: %v", err)
			}
			got := history.NewStore(home).Get("nightly")
			if got == nil || got.ExitCode != 0 || got.Reason != history.ReasonSuccess {
				t.Fatalf("history = %+v, want exit 0 %q", got, history.ReasonSuccess)
			}
			if followUps != 0 {
				t.Fatalf("failure notice enqueued %d times, want 0", followUps)
			}
		})
	}
}

func TestResolveDeliveryTargetOwnerTaskMustExist(t *testing.T) {
	cfg := &config.Config{
		Tasks: map[string]config.TaskConfig{
			"promo": {Runtime: "persistent", Owner: "marketing", Workspace: "/ignored"},
		},
	}
	target, err := resolveDeliveryTarget(cfg, "promo")
	if err != nil {
		t.Fatalf("resolveDeliveryTarget: %v", err)
	}
	if target.queueKey != "marketing" || target.tmux != "leo-marketing" {
		t.Errorf("queueKey=%q tmux=%q, want marketing / leo-marketing", target.queueKey, target.tmux)
	}
	spec := target.ensure
	if spec == nil || !spec.MustExist || spec.Implicit || spec.Name != "marketing" || spec.Task != "promo" {
		t.Fatalf("ensure = %+v, want MustExist owner spec for task promo", spec)
	}
	if spec.Template.Workspace != "" {
		t.Errorf("owner target must not carry a synthesized template: %+v", spec.Template)
	}
}

// capturedInjection is one prompt the daemon injected into a tmux session.
type capturedInjection struct{ tmux, prompt string }

// newCapturingDaemon is newTestDaemon whose injector records what it was
// asked to inject, so tests can assert the target session and prompt text.
func newCapturingDaemon(t *testing.T, home string, ensurer daemon.AgentEnsurer) func() []capturedInjection {
	t.Helper()
	var mu sync.Mutex
	var got []capturedInjection
	srv := newTestDaemon(t, home, ensurer)
	srv.SetInjector(func(_ context.Context, tmuxSession, prompt string) (*harness.Result, error) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, capturedInjection{tmuxSession, prompt})
		return &harness.Result{SessionID: "sid-123", Text: "done"}, nil
	})
	return func() []capturedInjection {
		mu.Lock()
		defer mu.Unlock()
		return append([]capturedInjection(nil), got...)
	}
}

func TestRunPersistentOwnerTaskEnqueuesIntoOwnerQueue(t *testing.T) {
	home := shortTempDir(t)
	ws := filepath.Join(home, "ws")
	promptFile := writePromptFile(t, ws)

	var specs []daemon.EnsureSpec
	injected := newCapturingDaemon(t, home, fakeEnsurer(func(_ context.Context, spec daemon.EnsureSpec) error {
		specs = append(specs, spec)
		return nil
	}))
	if err := agentstore.Save(home, agentstore.Record{Name: "marketing", Workspace: ws}); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		HomePath: home,
		Tasks: map[string]config.TaskConfig{
			"promo": {Runtime: "persistent", Owner: "marketing", Workspace: ws, PromptFile: promptFile},
		},
	}
	if err := runPersistent(cfg, "promo"); err != nil {
		t.Fatalf("runPersistent: %v", err)
	}
	if len(specs) != 1 || specs[0].Name != "marketing" || !specs[0].MustExist || specs[0].Task != "promo" {
		t.Fatalf("Ensure specs = %+v, want one MustExist spec for marketing/promo", specs)
	}
	got := injected()
	if len(got) != 1 || got[0].tmux != "leo-marketing" {
		t.Fatalf("injections = %+v, want one into leo-marketing", got)
	}
	recs, err := agentstore.Load(agentstore.FilePath(home))
	if err != nil {
		t.Fatal(err)
	}
	if recs["marketing"].SessionID != "sid-123" {
		t.Errorf("owner agentstore SessionID = %q, want sid-123", recs["marketing"].SessionID)
	}
}

// A missing owner fails the firing (history + a Leo Chat failure card) and,
// unlike template targets, never enqueues the channel follow-up notice: that
// notice would go through the same must-exist ensure and fail the same way.
func TestRunPersistentOwnerMissingRecordsFailure(t *testing.T) {
	home := shortTempDir(t)
	ws := filepath.Join(home, "ws")
	promptFile := writePromptFile(t, ws)
	// The record exists, so the preflight passes and the daemon's own ensure
	// step is what reports the owner unusable.
	if err := agentstore.Save(home, agentstore.Record{Name: "ghost", Workspace: ws}); err != nil {
		t.Fatal(err)
	}
	newTestDaemon(t, home, fakeEnsurer(func(_ context.Context, spec daemon.EnsureSpec) error {
		return fmt.Errorf("persistent task %q: owner agent %q does not exist", spec.Task, spec.Name)
	}))

	var followUps int
	prevFollow := enqueueFollowUp
	t.Cleanup(func() { enqueueFollowUp = prevFollow })
	enqueueFollowUp = func(context.Context, string, daemon.EnqueueRequest) { followUps++ }
	var cards []daemon.TaskFailureRequest
	prevCard := reportTaskFailure
	t.Cleanup(func() { reportTaskFailure = prevCard })
	reportTaskFailure = func(_ context.Context, _ string, req daemon.TaskFailureRequest) error {
		cards = append(cards, req)
		return nil
	}

	cfg := &config.Config{
		HomePath: home,
		Tasks: map[string]config.TaskConfig{
			"promo": {Runtime: "persistent", Owner: "ghost", Workspace: ws, PromptFile: promptFile,
				Channels: []string{"plugin:slack@official"}, NotifyOnFail: true},
		},
	}
	if err := runPersistent(cfg, "promo"); err == nil {
		t.Fatal("expected a failure for a missing owner agent")
	}
	got := history.NewStore(home).Get("promo")
	if got == nil || got.ExitCode == 0 || !strings.Contains(got.Reason, `persistent task "promo": owner agent "ghost" does not exist`) {
		t.Fatalf("history = %+v, want a failure naming the task and owner", got)
	}
	if followUps != 0 {
		t.Errorf("follow-up notice enqueued %d times, want 0 for an owner target", followUps)
	}
	if len(cards) != 1 || cards[0].Task != "promo" || !strings.Contains(cards[0].Error, `owner agent "ghost" does not exist`) {
		t.Fatalf("failure cards = %+v, want one for promo naming the owner", cards)
	}
}

func TestPersistentOwnerFailureWithoutNotifyOnFailPostsNoCard(t *testing.T) {
	var cards int
	prevCard := reportTaskFailure
	t.Cleanup(func() { reportTaskFailure = prevCard })
	reportTaskFailure = func(context.Context, string, daemon.TaskFailureRequest) error { cards++; return nil }

	cfg := &config.Config{
		HomePath: t.TempDir(),
		Tasks:    map[string]config.TaskConfig{"promo": {Runtime: "persistent", Owner: "ghost"}},
	}
	handlePersistentFailure(cfg, "promo", "boom", "run-1", time.Now(), runMeta{})
	if cards != 0 {
		t.Fatalf("cards = %d, want 0 without notify_on_fail", cards)
	}
}

// The marker/footer wrapping follows the harness of the agent that receives
// the prompt, not the task's own harness setting: a claude agent needs the
// invocation marker to correlate its Stop hook, a codex agent must get the
// bare prompt.
func TestRunPersistentOwnerPromptFormatFollowsOwnerHarness(t *testing.T) {
	for _, tc := range []struct {
		name, taskHarness, ownerHarness string
		wantMarker                      bool
	}{
		{"claude task, codex owner", "claude", "codex", false},
		{"codex task, claude owner", "codex", "claude", true},
		{"owner record without harness falls back to the task", "claude", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := shortTempDir(t)
			ws := filepath.Join(home, "ws")
			promptFile := writePromptFile(t, ws)
			injected := newCapturingDaemon(t, home, fakeEnsurer(func(context.Context, daemon.EnsureSpec) error { return nil }))
			if err := agentstore.Save(home, agentstore.Record{Name: "marketing", Workspace: ws, Harness: tc.ownerHarness}); err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{
				HomePath: home,
				Tasks: map[string]config.TaskConfig{
					"promo": {Runtime: "persistent", Owner: "marketing", Workspace: ws, PromptFile: promptFile, Harness: tc.taskHarness},
				},
			}
			if err := runPersistent(cfg, "promo"); err != nil {
				t.Fatalf("runPersistent: %v", err)
			}
			got := injected()
			if len(got) != 1 {
				t.Fatalf("injections = %+v, want 1", got)
			}
			if has := strings.Contains(got[0].prompt, "<!-- leo:invocation="); has != tc.wantMarker {
				t.Fatalf("prompt marker present = %v, want %v:\n%s", has, tc.wantMarker, got[0].prompt)
			}
		})
	}
}

// An old daemon ignores EnsureSpec.MustExist and would spawn the owner, so
// leo run checks for the owner's record itself and fails before enqueueing.
func TestRunPersistentOwnerWithoutRecordFailsBeforeEnqueue(t *testing.T) {
	home := shortTempDir(t)
	ws := filepath.Join(home, "ws")
	promptFile := writePromptFile(t, ws)
	var ensures int
	newTestDaemon(t, home, fakeEnsurer(func(context.Context, daemon.EnsureSpec) error { ensures++; return nil }))

	var followUps, cards int
	prevFollow := enqueueFollowUp
	t.Cleanup(func() { enqueueFollowUp = prevFollow })
	enqueueFollowUp = func(context.Context, string, daemon.EnqueueRequest) { followUps++ }
	prevCard := reportTaskFailure
	t.Cleanup(func() { reportTaskFailure = prevCard })
	reportTaskFailure = func(context.Context, string, daemon.TaskFailureRequest) error { cards++; return nil }

	cfg := &config.Config{
		HomePath: home,
		Tasks: map[string]config.TaskConfig{
			"promo": {Runtime: "persistent", Owner: "ghost", Workspace: ws, PromptFile: promptFile,
				Channels: []string{"plugin:slack@official"}, NotifyOnFail: true},
		},
	}
	err := runPersistent(cfg, "promo")
	if err == nil || !strings.Contains(err.Error(), `persistent task "promo": owner agent "ghost" does not exist`) {
		t.Fatalf("err = %v, want the missing-owner error", err)
	}
	if ensures != 0 {
		t.Errorf("daemon Ensure ran %d times, want 0: nothing may be enqueued for a missing owner", ensures)
	}
	got := history.NewStore(home).Get("promo")
	if got == nil || got.ExitCode == 0 || !strings.Contains(got.Reason, `owner agent "ghost" does not exist`) {
		t.Fatalf("history = %+v, want a failure naming the owner", got)
	}
	if followUps != 0 || cards != 1 {
		t.Errorf("followUps=%d cards=%d, want 0 and 1", followUps, cards)
	}
}

// The follow-up channel notice is skipped only when the owner cannot be
// reached (the notice would fail the same way). Any other failure behaves
// like a template task: the notice goes into the agent.
func TestPersistentOwnerFailureFollowUpDependsOnReachability(t *testing.T) {
	for _, tc := range []struct {
		name, reason            string
		wantFollowUps, wantCard int
	}{
		{"agent turn failed", "task: timeout", 1, 0},
		{"ensure failed", `task: ensure: persistent task "promo": owner agent "ghost" is not running (status restarting)`, 0, 1},
		{"owner has no record", `owner unavailable: persistent task "promo": owner agent "ghost" does not exist`, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var followUps, cards int
			prevFollow := enqueueFollowUp
			t.Cleanup(func() { enqueueFollowUp = prevFollow })
			enqueueFollowUp = func(context.Context, string, daemon.EnqueueRequest) { followUps++ }
			prevCard := reportTaskFailure
			t.Cleanup(func() { reportTaskFailure = prevCard })
			reportTaskFailure = func(context.Context, string, daemon.TaskFailureRequest) error { cards++; return nil }

			cfg := &config.Config{
				HomePath: t.TempDir(),
				Tasks: map[string]config.TaskConfig{"promo": {Runtime: "persistent", Owner: "ghost",
					Channels: []string{"plugin:slack@official"}, NotifyOnFail: true}},
			}
			handlePersistentFailure(cfg, "promo", tc.reason, "run-1", time.Now(), runMeta{})
			if followUps != tc.wantFollowUps || cards != tc.wantCard {
				t.Fatalf("followUps=%d cards=%d, want %d and %d", followUps, cards, tc.wantFollowUps, tc.wantCard)
			}
		})
	}
}
