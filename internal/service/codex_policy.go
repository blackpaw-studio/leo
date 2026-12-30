package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/blackpaw-studio/leo/internal/codexapp"
	"github.com/blackpaw-studio/leo/internal/harness/codex"
)

// Leo's permission flags reach an app-server as -c overrides, which codex
// calls deprecated there. One it stopped honouring would leave an agent with
// other permissions than leo asked for, so each launch is compared with what
// codex says it applied.

const (
	// A thread cannot be read until codex has recorded its first turn.
	policyRetry    = 200 * time.Millisecond
	policyAttempts = 150
)

// codexPolicy is a codex permission setup in config.toml's words. In what leo
// asked for, "" is a setting it left to codex.
type codexPolicy struct{ approval, sandbox, reviewer string }

var errPolicyUnsaid = errors.New("codex did not say what its thread uses")

// askedCodexPolicy is what a launch argv asks the app-server for.
func askedCodexPolicy(args []string) codexPolicy {
	server, _, err := codex.SplitArgs(args)
	if err != nil {
		return codexPolicy{} // the wrapper runs this launch directly
	}
	var asked codexPolicy
	for _, arg := range server {
		key, value, _ := strings.Cut(arg, "=")
		switch key {
		case "approval_policy":
			asked.approval = strings.Trim(value, `"`)
		case "sandbox_mode":
			asked.sandbox = strings.Trim(value, `"`)
		case "approvals_reviewer":
			asked.reviewer = strings.Trim(value, `"`)
		}
	}
	return asked
}

// differs says how got departs from what was asked for, "" when it does not.
func (asked codexPolicy) differs(got codexPolicy) string {
	var out []string
	for _, setting := range []struct{ name, asked, got string }{
		{"approval policy", asked.approval, got.approval},
		{"approvals reviewer", asked.reviewer, got.reviewer},
		{"sandbox", asked.sandbox, got.sandbox},
	} {
		if setting.asked != "" && setting.asked != setting.got {
			out = append(out, fmt.Sprintf("the %s is %s, not %s", setting.name, setting.got, setting.asked))
		}
	}
	return strings.Join(out, " and ")
}

// policyCheck compares run's settings with asked: once as soon as the session
// is up, and once after the first turn that starts in this launch. The first
// can be too early: a new thread cannot be read before it has a turn, and one
// being resumed shows the server's own settings until it is loaded, which the
// wrapper does before the session is up only when a model is set; otherwise the
// TUI does.
// The first difference is logged and reported to the OnWarning handler. nil
// means there is nothing to compare.
func (s *Supervisor) policyCheck(id *procIdentity, run *codexRun, workspace string, asked codexPolicy) func(context.Context) {
	if asked == (codexPolicy{}) {
		return nil
	}
	return func(ctx context.Context) {
		defer close(run.checked)
		mode, err := run.session.Settled(ctx)
		if err != nil || mode != codexapp.ModeAppServer {
			return
		}
		firstRead, turnStarted := s.readThreadPolicy, run.tookTurn
		if !run.session.Current().Used {
			firstRead = func(ctx context.Context, run *codexRun) (codexPolicy, error) {
				return readConfigPolicy(ctx, run.launch.Socket(), workspace)
			}
			turnStarted = run.used // sooner than reading the turn itself
		}
		if s.reportPolicy(ctx, id, run, asked, firstRead) {
			return
		}
		select {
		case <-turnStarted:
			s.reportPolicy(ctx, id, run, asked, s.readThreadPolicy)
		case <-ctx.Done():
		}
	}
}

// reportPolicy warns when what read finds differs from asked, and says whether
// it did.
func (s *Supervisor) reportPolicy(ctx context.Context, id *procIdentity, run *codexRun, asked codexPolicy, read func(context.Context, *codexRun) (codexPolicy, error)) bool {
	got, err := read(ctx, run)
	if err == nil && asked.reviewer != "" && got.reviewer == "" {
		err = errPolicyUnsaid
	}
	if err != nil {
		if ctx.Err() == nil {
			fmt.Fprintf(os.Stderr, "[%s] warning: could not check the permissions codex is using: %v\n", id.Name(), err)
		}
		return false
	}
	diff := asked.differs(got)
	if diff == "" {
		return false
	}
	s.warnCodex(id.Name(), fmt.Sprintf("Codex is not using the permissions Leo asked for: %s. Stop the agent if that is not intended; its codex version or config.toml may be overriding harness_options.", diff))
	return true
}

func readConfigPolicy(ctx context.Context, socket, workspace string) (codexPolicy, error) {
	conn, err := codexapp.Dial(ctx, socket)
	if err != nil {
		return codexPolicy{}, err
	}
	defer func() { _ = conn.Close() }()
	var res struct {
		Config struct {
			Approval json.RawMessage `json:"approval_policy"`
			Reviewer string          `json:"approvals_reviewer"`
			Sandbox  string          `json:"sandbox_mode"`
		} `json:"config"`
	}
	if err := conn.Call(ctx, "config/read", map[string]any{"cwd": workspace, "excludeOrigins": true}, &res); err != nil {
		return codexPolicy{}, err
	}
	return codexPolicy{
		approval: approvalName(res.Config.Approval),
		sandbox:  sandboxName(res.Config.Sandbox),
		reviewer: cmp.Or(res.Config.Reviewer, "unset"),
	}, nil
}

// readThreadPolicy reads the settings of the thread on screen. An empty
// reviewer is one codex did not name, which matters only to a launch that asked
// for one.
func (s *Supervisor) readThreadPolicy(ctx context.Context, run *codexRun) (codexPolicy, error) {
	conn, err := codexapp.Dial(ctx, run.launch.Socket())
	if err != nil {
		return codexPolicy{}, err
	}
	defer func() { _ = conn.Close() }()
	var res struct {
		Approval json.RawMessage `json:"approvalPolicy"`
		Reviewer string          `json:"approvalsReviewer"`
		Sandbox  struct {
			Type string `json:"type"`
		} `json:"sandbox"`
	}
	after := s.codex.after
	if after == nil {
		after = time.After
	}
	thread := run.session.Current().Thread
	for range policyAttempts {
		err = conn.Call(ctx, "thread/resume", map[string]any{"threadId": thread, "excludeTurns": true}, &res)
		var refused *codexapp.RPCError
		if !errors.As(err, &refused) {
			break
		}
		select {
		case <-after(policyRetry):
		case <-ctx.Done():
			return codexPolicy{}, ctx.Err()
		}
	}
	switch {
	case err != nil:
		return codexPolicy{}, err
	case len(res.Approval) == 0 || res.Sandbox.Type == "":
		return codexPolicy{}, errPolicyUnsaid
	}
	return codexPolicy{approval: approvalName(res.Approval), sandbox: sandboxName(res.Sandbox.Type), reviewer: res.Reviewer}, nil
}

// approvalName names an approval policy, which codex reports as a word or, for
// per-category rules, as an object.
func approvalName(raw json.RawMessage) string {
	var word string
	switch {
	case len(raw) == 0 || string(raw) == "null":
		return "unset"
	case json.Unmarshal(raw, &word) == nil:
		return word
	}
	return "granular"
}

// sandboxName is a sandbox in config.toml's words. A thread reports it in
// others.
func sandboxName(reported string) string {
	switch reported {
	case "":
		return "unset"
	case "readOnly":
		return "read-only"
	case "workspaceWrite":
		return "workspace-write"
	case "dangerFullAccess":
		return "danger-full-access"
	}
	return reported
}

// warnCodex logs a problem the user should act on and hands it to the
// OnWarning handler.
func (s *Supervisor) warnCodex(agent, text string) {
	fmt.Fprintf(os.Stderr, "[%s] error: %s\n", agent, text)
	s.mu.RLock()
	fn := s.codex.onWarning
	s.mu.RUnlock()
	if fn != nil {
		fn(agent, text)
	}
}

// OnWarning registers fn for problems with an agent that the user should act
// on. A later call replaces fn.
func (r CodexRouter) OnWarning(fn func(agent, text string)) {
	r.sv.mu.Lock()
	defer r.sv.mu.Unlock()
	r.sv.codex.onWarning = fn
}
