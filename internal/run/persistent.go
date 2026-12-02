package run

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/blackpaw-studio/leo/internal/agent"
	"github.com/blackpaw-studio/leo/internal/agentstore"
	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/daemon"
	"github.com/blackpaw-studio/leo/internal/history"
)

// persistentImpl is a seam for tests to override the runPersistent dispatch.
var persistentImpl = runPersistent

// deliveryTarget describes where a persistent task's prompt is delivered:
// the router's FIFO queue key, the concrete tmux session to inject into, and
// the ensure-exists spec the daemon must satisfy before injecting.
type deliveryTarget struct {
	queueKey string
	tmux     string
	ensure   *daemon.EnsureSpec
}

// resolveDeliveryTarget picks a persistent task's delivery target.
// config.ResolveTaskTarget resolves the target agent (explicit via
// `template:`, or implicit/synthesized from the task itself) and the daemon
// ensures it is spawned/resumed before injection.
func resolveDeliveryTarget(cfg *config.Config, taskName string) (deliveryTarget, error) {
	task, ok := cfg.Tasks[taskName]
	if !ok {
		return deliveryTarget{}, fmt.Errorf("task %q not found", taskName)
	}
	target, err := cfg.ResolveTaskTarget(taskName)
	if err != nil {
		return deliveryTarget{}, fmt.Errorf("resolving agent target for task %q: %w", taskName, err)
	}
	agentName := target.Agent
	return deliveryTarget{
		queueKey: agentName,
		tmux:     agent.SessionName(agentName),
		ensure: &daemon.EnsureSpec{
			Name:         agentName,
			TemplateName: task.Template,
			Template:     target.Template,
			Implicit:     target.Kind == config.TargetImplicit,
			// An owner target is an existing agent: resume it, never spawn.
			MustExist: target.Kind == config.TargetOwner,
			Task:      taskName,
		},
	}, nil
}

// Prefixes of failure reasons that mean the owner agent cannot be reached at
// all: "task: ensure: " is the daemon's ensure step failing (see the session
// router), ownerUnavailablePrefix is leo run's own preflight.
const (
	daemonEnsureFailurePrefix = "task: ensure: "
	ownerUnavailablePrefix    = "owner unavailable: "
)

// ownerUnreachable reports whether a failure reason means the owner agent
// could not be ensured, so a follow-up notice injected into it would fail the
// same way.
func ownerUnreachable(reason string) bool {
	return strings.HasPrefix(reason, daemonEnsureFailurePrefix) || strings.HasPrefix(reason, ownerUnavailablePrefix)
}

// checkOwnerExists fails an owner-targeted firing when the owner has no
// agentstore record. The daemon enforces the same rule (EnsureSpec.MustExist),
// but a daemon older than this check ignores that field and would spawn a bare
// agent from the empty owner template, so leo run refuses first. An unreadable
// store is left to the daemon to judge.
func checkOwnerExists(cfg *config.Config, taskName string, target deliveryTarget) error {
	if target.ensure == nil || !target.ensure.MustExist {
		return nil
	}
	stored, err := agentstore.Load(agentstore.FilePath(cfg.HomePath))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if _, ok := stored[target.queueKey]; ok {
		return nil
	}
	return fmt.Errorf("persistent task %q: owner agent %q does not exist", taskName, target.queueKey)
}

// wrapPromptForPersistent prepends the leo invocation marker and (when
// channels are non-empty) appends the delivery footer. The marker lets the
// Claude-side Stop hook correlate its session_id with the daemon's pending
// invocation, and the footer tells the agent which plugin to deliver via.
func wrapPromptForPersistent(invID, body string, channels []string) string {
	marker := fmt.Sprintf("<!-- leo:invocation=%s -->\n", invID)
	if len(channels) == 0 {
		return marker + body
	}
	return marker + body + "\n\n---\nWhen finished, deliver your final reply to the user via these channel plugin(s): " +
		strings.Join(channels, ", ") + ".\n"
}

// persistentHarness is the harness of the agent a persistent task's prompt is
// injected into. For an owner target that is the owner's stored harness: the
// agent already exists, so its own harness decides the prompt format and how
// completion is correlated, not the task's setting. It falls back to the
// task's harness for every other target and when the owner has no stored
// harness (or no record yet).
func persistentHarness(cfg *config.Config, taskName string, task config.TaskConfig) string {
	target, err := cfg.ResolveTaskTarget(taskName)
	if err != nil || target.Kind != config.TargetOwner {
		return cfg.TaskHarness(task)
	}
	stored, err := agentstore.Load(agentstore.FilePath(cfg.HomePath))
	if err != nil {
		return cfg.TaskHarness(task)
	}
	if h := stored[target.Agent].Harness; h != "" {
		return h
	}
	return cfg.TaskHarness(task)
}

// promptForPersistent renders the prompt to enqueue for a persistent task,
// branching on the harness of the agent receiving it. claude keeps wrapPromptForPersistent's
// marker+footer wrap byte-identical (completion arrives later via the
// Stop-hook Report path, which needs the marker to correlate). Non-claude
// harnesses enqueue the bare assembled prompt: the daemon completes them
// from the agent's own turn hooks, matching the submitted prompt text
// against this one, so there is no marker to correlate and none to put in
// the model's context. Channels are never non-empty
// here for a non-claude task — SupportsChannels()==false is enforced at
// config validation — so there is no delivery footer to omit either.
func promptForPersistent(harnessName string, task config.TaskConfig, invID, body string) string {
	if harnessName == "claude" {
		return wrapPromptForPersistent(invID, body, task.Channels)
	}
	return body
}

// runPersistent dispatches a task through the daemon's router into its
// target agent's tmux session, rather than spawning a fresh claude process.
// It enqueues the prompt, long-polls for completion, persists the session id
// on success, and records history.
func runPersistent(cfg *config.Config, taskName string) error {
	task, err := resolveTask(cfg, taskName)
	if err != nil {
		return err
	}

	targetHarness := persistentHarness(cfg, taskName, task)
	meta := runMeta{Workspace: cfg.TaskWorkspace(task), Model: cfg.TaskModel(task), Harness: targetHarness}
	runID, runStartedAt := publishTaskRunStarted(taskName, meta)

	// finished guards the deferred fallback below so every one of this
	// function's five return paths (all of which already call
	// handlePersistentFailure or publish success below) never double-fires a
	// terminal event. Mirrors internal/run.Run's finishRun/defer structure —
	// see its doc comment for why a started-but-never-finished run is a real
	// bug class: it reports a phantom in-flight run until the run log evicts
	// it, and a stream consumer waits forever for an event that never comes.
	// Latent today (every existing return path remembers to set finished),
	// but this removes the fragility of relying on that discipline holding
	// for every future edit.
	finished := false
	defer func() {
		if !finished {
			recordPersistentFailure(cfg, taskName, "internal: runPersistent returned without a terminal event", runID, runStartedAt, meta)
		}
	}()

	target, err := resolveDeliveryTarget(cfg, taskName)
	if err != nil {
		finished = true
		handlePersistentFailure(cfg, taskName, err.Error(), runID, runStartedAt, meta)
		return err
	}
	if err := checkOwnerExists(cfg, taskName, target); err != nil {
		finished = true
		handlePersistentFailure(cfg, taskName, ownerUnavailablePrefix+err.Error(), runID, runStartedAt, meta)
		return err
	}
	body, err := assemblePrompt(cfg, task)
	if err != nil {
		wrapped := fmt.Errorf("assembling prompt: %w", err)
		finished = true
		handlePersistentFailure(cfg, taskName, wrapped.Error(), runID, runStartedAt, meta)
		return wrapped
	}
	invID := newInvocationID16()
	wrapped := promptForPersistent(targetHarness, task, invID, body)

	timeout := cfg.TaskTimeout(task)
	// Allow a small grace window on top of the per-task timeout so the
	// daemon's own deadline fires (and reports a clean "timeout" result)
	// before our long-poll context cancels and we lose the result entirely.
	ctx, cancel := context.WithTimeout(context.Background(), timeout+30*time.Second)
	defer cancel()

	enq, err := daemon.EnqueueTask(ctx, cfg.HomePath, daemon.EnqueueRequest{
		InvocationID: invID,
		Session:      target.queueKey,
		TmuxSession:  target.tmux,
		Task:         taskName,
		RunID:        runID,
		Prompt:       wrapped,
		Channels:     task.Channels,
		QueueMax:     task.QueueMax,
		Timeout:      timeout,
		Ensure:       target.ensure,
	})
	if err != nil {
		finished = true
		handlePersistentFailure(cfg, taskName, fmt.Sprintf("enqueue: %v", err), runID, runStartedAt, meta)
		return fmt.Errorf("enqueue: %w", err)
	}
	if !enq.Accepted {
		finished = true
		handlePersistentFailure(cfg, taskName, "rejected: "+enq.Reason, runID, runStartedAt, meta)
		return fmt.Errorf("enqueue rejected: %s", enq.Reason)
	}

	aw, err := daemon.AwaitTask(ctx, cfg.HomePath, enq.InvocationID)
	if err != nil {
		finished = true
		handlePersistentFailure(cfg, taskName, fmt.Sprintf("await: %v", err), runID, runStartedAt, meta)
		return fmt.Errorf("await: %w", err)
	}
	if !aw.OK {
		finished = true
		handlePersistentFailure(cfg, taskName, "task: "+aw.Err, runID, runStartedAt, meta)
		return fmt.Errorf("task failed: %s", aw.Err)
	}

	// Persist the discovered session id onto the agentstore record itself —
	// target.queueKey is the agent's name — so agent.Manager.Resume/
	// RestoreAgents pick it up the same way a spawn or resume would.
	if aw.SessionID != "" {
		if err := agentstore.Update(cfg.HomePath, target.queueKey, func(rec agentstore.Record) agentstore.Record {
			rec.SessionID = aw.SessionID
			return rec
		}); err != nil {
			// Non-fatal: the task succeeded; we just couldn't persist
			// the session id for next-run resume.
			fmt.Printf("warning: failed to persist session id: %v\n", err)
		}
	}
	finished = true
	_, durationMS := publishTaskRunFinished(runID, taskName, runStartedAt, true, history.ReasonSuccess, meta)
	hist := history.NewStore(cfg.HomePath)
	if err := hist.RecordTimed(taskName, 0, history.ReasonSuccess, "", runStartedAt, durationMS); err != nil {
		fmt.Printf("warning: failed to record history: %v\n", err)
	}
	return nil
}

// enqueueFollowUp is a seam for tests. In production it fires a follow-up
// failure-notice prompt back into the same session (no claude -p).
var enqueueFollowUp = func(ctx context.Context, homePath string, req daemon.EnqueueRequest) {
	_, _ = daemon.EnqueueTask(ctx, homePath, req)
}

// handlePersistentFailure publishes the run's failed event, records a failed
// history entry, and — when the task has notify_on_fail set with non-empty
// channels — enqueues a brief follow-up failure notice into the same
// persistent session. runID/startedAt/meta must be the values
// publishTaskRunStarted returned for this firing, so the failed event
// correlates with its started event and carries the same resolved
// Workspace/Model/Harness.
func handlePersistentFailure(cfg *config.Config, taskName, reason, runID string, startedAt time.Time, meta runMeta) {
	recordPersistentFailure(cfg, taskName, reason, runID, startedAt, meta)

	task, ok := cfg.Tasks[taskName]
	if !ok {
		return
	}
	if !task.NotifyOnFail {
		return
	}
	target, err := resolveDeliveryTarget(cfg, taskName)
	if err != nil {
		return
	}
	if target.ensure != nil && target.ensure.MustExist && ownerUnreachable(reason) {
		// The follow-up notice would run through the same must-exist ensure and
		// fail the same way when the owner cannot be ensured, so surface the
		// failure as a Leo Chat card instead. Any other owner failure falls
		// through to the follow-up notice, like a template task.
		postFailureCard(cfg, taskName, runID, 1, errors.New(reason), "")
		return
	}
	if len(task.Channels) == 0 {
		return
	}
	body := fmt.Sprintf(
		"The previous task %q failed: %s. Send a brief failure notice to the user via channels: %s.",
		taskName, reason, strings.Join(task.Channels, ", "),
	)
	invID := newInvocationID16()
	wrapped := wrapPromptForPersistent(invID, body, task.Channels)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	enqueueFollowUp(ctx, cfg.HomePath, daemon.EnqueueRequest{
		InvocationID: invID,
		Session:      target.queueKey,
		TmuxSession:  target.tmux,
		Task:         taskName + ":notify",
		Prompt:       wrapped,
		Channels:     task.Channels,
		QueueMax:     0, // default = 5; failure notice should not be rejected
		Timeout:      60 * time.Second,
		Ensure:       target.ensure,
	})
	// Fire-and-forget: we do NOT await the result. The pump processes the
	// notice once the original task's slot clears (Report or timeout); if
	// the queue is at QueueMax the notice is silently dropped. The `leo run`
	// subprocess exits without blocking on the notice either way.
}

// recordPersistentFailure publishes the run's failed event and writes a
// failed entry to the history store. History errors are swallowed (with a
// warning) because the task itself has already failed and we don't want to
// mask that error.
func recordPersistentFailure(cfg *config.Config, taskName, reason, runID string, startedAt time.Time, meta runMeta) {
	_, durationMS := publishTaskRunFinished(runID, taskName, startedAt, false, reason, meta)
	hist := history.NewStore(cfg.HomePath)
	if err := hist.RecordTimed(taskName, 1, reason, "", startedAt, durationMS); err != nil {
		fmt.Printf("warning: failed to record history: %v\n", err)
	}
}

// newInvocationID16 returns a random 16-byte hex-encoded id (32 chars).
// Matches the daemon's internal newInvocationID() shape so markers and
// router ids are interchangeable.
func newInvocationID16() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
