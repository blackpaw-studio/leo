package consult

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/harness"
	claudeharness "github.com/blackpaw-studio/leo/internal/harness/claude"
)

// SendWithConfig sends to interactive sessions or starts a new native
// invocation for a completed headless dispatch.
func (d *Dispatcher) SendWithConfig(ctx context.Context, cfg *config.Config, id, message string) (SendResult, error) {
	d.ApplyConfig(cfg)
	rec, _, err := d.lookup(id)
	if err != nil {
		return SendResult{}, fmt.Errorf("unknown dispatch %s", id)
	}
	if rec.Mode == ModeInteractive {
		return d.sendInteractive(ctx, cfg, id, message)
	}
	return d.continueHeadless(cfg, rec, message)
}

func (d *Dispatcher) continueHeadless(cfg *config.Config, rec Record, message string) (SendResult, error) {
	unlock := d.serialLocks([]string{rec.ID})
	defer unlock()
	for _, ch := range message {
		if (ch < 0x20 && ch != '\n') || ch == 0x7f {
			return SendResult{}, invalidf("message contains control characters")
		}
	}
	if cfg == nil {
		return SendResult{}, errors.New("configuration is required for headless continuation")
	}
	// Refresh after acquiring the per-run serialization lock.
	rec, state, _ := d.lookup(rec.ID)
	if rec.Mode == "" {
		rec.Mode = ModeHeadless
	}
	if rec.Status == StatusRunning {
		// A one-shot process has no input channel to steer through.
		return SendResult{}, errors.New("dispatch is running; steering is not supported for headless dispatches")
	}
	if !rec.Status.Terminal() {
		return SendResult{}, fmt.Errorf("dispatch is %s", rec.Status)
	}
	if rec.SessionID == "" {
		return SendResult{}, errors.New("dispatch has no resumable session id")
	}
	if state != nil {
		select {
		case <-state.done:
		default:
			return SendResult{}, errors.New("dispatch process is still being reaped")
		}
	}
	tmpl, ok := cfg.Templates[rec.Template]
	if !ok {
		return SendResult{}, fmt.Errorf("template %q no longer exists", rec.Template)
	}
	h, err := harness.Get(cfg.TemplateHarness(tmpl))
	if err != nil {
		return SendResult{}, err
	}
	if h.Name() != rec.Harness {
		return SendResult{}, fmt.Errorf("template %q harness changed from %q to %q", rec.Template, rec.Harness, h.Name())
	}
	if len(h.SessionArgs(harness.SessionState{Mode: harness.SessionResume, ID: rec.SessionID})) == 0 {
		return SendResult{}, fmt.Errorf("harness %q does not support headless continuation", h.Name())
	}
	decoded, err := h.DecodeOptions(cfg.TemplateHarnessOptions(tmpl))
	if err != nil {
		return SendResult{}, fmt.Errorf("template %q harness_options: %w", rec.Template, err)
	}
	tmplEnv, secretValues, err := cfg.DispatchLaunchEnv(tmpl, rec.InheritedEnvironments, d.Env)
	if err != nil {
		return SendResult{}, fmt.Errorf("template %q: %w", rec.Template, err)
	}
	if opts, ok := decoded.(claudeharness.Options); ok {
		var warnings []string
		decoded, warnings = resolveClaudeDispatchOptions(cfg, tmpl, "dispatch", opts, tmplEnv, d.LeoMCP, rec.AdditionalMCPServers)
		logDispatchWarnings(rec.ID, rec.Template, warnings)
	}
	decoded, childEnv := d.headlessChildMCP(cfg, tmpl, decoded, rec.ID)
	decoded = withRunIdentity(decoded, rec.ID)
	cwd, recreate, err := d.resumeWorkspace(rec)
	if err != nil {
		return SendResult{}, err
	}
	spec := harness.LaunchSpec{Kind: harness.KindTask, Name: rec.Name, Model: rec.Model, Effort: rec.Effort, MaxTurns: cfg.TemplateMaxTurns(tmpl), Workspace: cwd, Prompt: message, Options: decoded, Dispatched: true, Session: harness.SessionState{Mode: harness.SessionResume, ID: rec.SessionID}, ReadOnly: readOnlyFor(rec), Env: tmplEnv}
	if spec.ReadOnly != nil && !harness.SupportsReadOnlySandbox(h) {
		return SendResult{}, fmt.Errorf("harness %q has no enforceable read-only sandbox for this read-granted run", h.Name())
	}
	if spec.Name == "" {
		spec.Name = "dispatch"
	}
	// The private MCP config file lives with the turn: removed again unless
	// the turn launches (complete removes it once the turn ends).
	mcpConfigFile := ""
	launching := false
	if claudeOpts, ok := spec.Options.(claudeharness.Options); ok && claudeOpts.StrictMCPConfigPrivate {
		mcpConfigFile = dispatchMCPConfigPath(cfg.HomePath, rec.ID)
		// The file exists before this run is published as non-terminal
		// (below); guard it from the startup sweep until then.
		defer d.guardRunFiles(rec.ID)()
		defer func() {
			if !launching {
				removeIfExists(mcpConfigFile, "mcp config", rec.ID)
			}
		}()
		opts, err := claudeharness.MaterializeStrictMCPConfig(claudeOpts, mcpConfigFile)
		if err != nil {
			return SendResult{}, fmt.Errorf("writing the %s MCP config: %w", h.Name(), err)
		}
		spec.Options = opts
		if d.afterContinuationMCPWrite != nil {
			d.afterContinuationMCPWrite()
		}
	}
	_, err = h.Args(spec)
	if err != nil {
		return SendResult{}, fmt.Errorf("building %s resume args: %w", h.Name(), err)
	}
	harnessEnv, err := h.Env(spec)
	if err != nil {
		return SendResult{}, fmt.Errorf("building %s resume env: %w", h.Name(), err)
	}
	if err := prepareHeadlessFn(h, tmplEnv, d.LeoMCP.Executable()); err != nil {
		return SendResult{}, err
	}

	// A continuation makes a finished run live again, so a nested one passes
	// the same depth and descendant admission as a start, atomically with
	// going live (nestMu is held until the state is registered below).
	d.nestMu.Lock()
	nestHeld := true
	defer func() {
		if nestHeld {
			d.nestMu.Unlock()
		}
	}()
	if rec.ParentDispatchID != "" {
		if _, err := d.admitNested(rec.ParentDispatchID); err != nil {
			return SendResult{}, err
		}
	}

	d.mu.Lock()
	// With every slot busy the continuation takes a place in the shared FIFO
	// line instead of being rejected; a nil waiter means the slot is held.
	slots := d.limiter(rec.SlotExempt)
	waiter, _ := slots.AcquireOrEnqueue()
	giveUpSlot := func() {
		if waiter != nil {
			slots.Cancel(waiter)
			return
		}
		slots.Release()
	}
	if recreate {
		if err := os.MkdirAll(filepath.Dir(rec.Worktree), dirPerm); err != nil {
			giveUpSlot()
			d.mu.Unlock()
			return SendResult{}, err
		}
		if err := d.addWorktree(rec); err != nil {
			giveUpSlot()
			d.mu.Unlock()
			return SendResult{}, fmt.Errorf("recreating retained worktree: %w", err)
		}
	}
	// Rebuild after recreation: Codex discovers Git metadata while rendering
	// its sandbox writable roots.
	args, err := h.Args(spec)
	if err != nil {
		var rollbackErr error
		if recreate {
			rollbackErr = d.rollbackRecreatedWorktreeLocked(rec)
		}
		giveUpSlot()
		d.mu.Unlock()
		return SendResult{}, errors.Join(fmt.Errorf("building %s resume args after workspace preparation: %w", h.Name(), err), rollbackErr)
	}
	prospective := rec
	if state != nil {
		prospective = cloneRecord(state.record)
	}
	prospective.Mode = ModeHeadless
	if len(prospective.Turns) == 0 {
		synthesizeOpeningTurn(&prospective)
	}
	now := d.now()
	turn := Turn{TurnID: fmt.Sprintf("%s#%d", rec.ID, len(prospective.Turns)+1), Source: TurnSourceOrchestrator, StartedAt: now, Delivered: false, SlotHeld: waiter == nil, Queued: waiter != nil, Text: message}
	prospective.Turns = append(prospective.Turns, turn)
	prospective.Status, prospective.Text, prospective.Error = StatusQueued, "", ""
	prospective.EndedAt, prospective.Cwd = time.Time{}, cwd
	if prospective.WorktreeState == WorktreeRemoved {
		prospective.WorktreeState = WorktreePresent
	}
	prospective.UsageInvocations = append(prospective.UsageInvocations, InvocationUsage{StartedAt: now})
	done := make(chan struct{})
	runCtx, cancel := context.WithCancel(d.daemonCtx)
	handle, openErr := d.recorder.Resume(cloneRecord(prospective))
	if openErr != nil {
		cancel()
		var rollbackErr error
		if recreate {
			rollbackErr = d.rollbackRecreatedWorktreeLocked(rec)
		}
		giveUpSlot()
		d.mu.Unlock()
		return SendResult{}, errors.Join(fmt.Errorf("reopening dispatch recording: %w", openErr), rollbackErr)
	}
	if state == nil {
		state = newRunState(prospective, handle, done, cancel)
		d.runs[rec.ID] = state
	}
	state.record, state.handle = prospective, handle
	state.mcpEnv = childEnv
	state.mcpConfigFile = mcpConfigFile
	state.scrub = state.scrub.With(secretValues)
	state.done, state.cancel = done, cancel
	d.persistLocked(state, "turn")
	d.mu.Unlock()
	d.nestMu.Unlock()
	nestHeld = false
	launching = true
	// A turn that holds its slot launches at once, so its start outcome is
	// the send's outcome: delivered only after cmd.Start succeeds, and a
	// start failure is an error. A queued turn launches whenever a slot
	// opens; its caller learns the outcome from the turn id.
	var launched chan error
	if waiter == nil {
		launched = make(chan error, 1)
	}
	d.spawn(func() {
		d.runInvocation(runCtx, state, done, h, rec.Model, tmplEnv, args, harnessEnv, cwd, rec.Timeout, waiter, launched)
	})
	if launched != nil {
		if err := <-launched; err != nil {
			return SendResult{}, fmt.Errorf("continuing dispatch %s: %w", rec.ID, err)
		}
	}
	return SendResult{TurnID: turn.TurnID, Delivered: waiter == nil, Queued: waiter != nil}, nil
}

func (d *Dispatcher) rollbackRecreatedWorktreeLocked(rec Record) error {
	if _, err := d.git("-C", rec.RepositoryRoot, "worktree", "remove", rec.Worktree); err == nil {
		return nil
	} else {
		if state := d.runs[rec.ID]; state != nil {
			state.record.WorktreeState = WorktreeKept
			d.persistRecordLocked(state)
		} else if writer, ok := d.recorder.(interface{ PersistRecord(Record) error }); ok {
			kept := cloneRecord(rec)
			kept.WorktreeState = WorktreeKept
			if persistErr := writer.PersistRecord(kept); persistErr != nil {
				return errors.Join(fmt.Errorf("rolling back recreated worktree; retained as kept: %w", err), fmt.Errorf("persisting kept worktree: %w", persistErr))
			}
		}
		return fmt.Errorf("rolling back recreated worktree; retained as kept: %w", err)
	}
}

func synthesizeOpeningTurn(rec *Record) {
	if rec.Mode == "" {
		rec.Mode = ModeHeadless
	}
	outcome := TurnFinished
	if rec.Status != StatusDone {
		outcome = TurnInterrupted
	}
	turnID := rec.ID + "#1"
	rec.Turns = append(rec.Turns, Turn{TurnID: turnID, Source: TurnSourceOrchestrator, StartedAt: rec.StartedAt, EndedAt: rec.EndedAt, Delivered: true, Outcome: outcome, Status: rec.Status, Error: rec.Error, Text: rec.Text})
	if notification, ok := rec.Notifications[rec.ID]; ok {
		if rec.Notifications == nil {
			rec.Notifications = make(map[string]Notification)
		}
		if _, exists := rec.Notifications[turnID]; !exists {
			rec.Notifications[turnID] = notification
		}
		delete(rec.Notifications, rec.ID)
	}
}

func (d *Dispatcher) resumeWorkspace(rec Record) (string, bool, error) {
	if rec.Isolation != "worktree" {
		if info, err := os.Stat(rec.Cwd); err != nil || !info.IsDir() {
			return "", false, errors.New("dispatch workspace is unavailable")
		}
		return rec.Cwd, false, nil
	}
	switch rec.WorktreeState {
	case WorktreeKept, WorktreeDeferred, WorktreePresent:
		// A completed run's worktree not yet collected is as good as a kept
		// one: its caller can follow up before the collection runs.
		if info, err := os.Stat(rec.Worktree); err != nil || !info.IsDir() {
			return "", false, errors.New("retained worktree is unavailable")
		}
		return rec.Worktree, false, nil
	case WorktreeRemoved:
		head, err := d.git("-C", rec.RepositoryRoot, "rev-parse", "--verify", rec.Branch+"^{commit}")
		if err != nil {
			// Cleanup deletes a branch whose tip another ref reaches. When
			// that tip was the base commit, the branch is recreated from it.
			if rec.BranchTip != "" && rec.BranchTip == rec.BaseCommit {
				if _, baseErr := d.git("-C", rec.RepositoryRoot, "rev-parse", "--verify", "--quiet", rec.BaseCommit+"^{commit}"); baseErr == nil {
					return rec.Worktree, true, nil
				}
			}
			return "", false, errors.New("retained worktree branch is gone")
		}
		if strings.TrimSpace(string(head)) != rec.BaseCommit {
			return "", false, errors.New("retained worktree branch no longer points at base commit")
		}
		return rec.Worktree, true, nil
	default:
		return "", false, fmt.Errorf("worktree is not retained (state %q)", rec.WorktreeState)
	}
}
