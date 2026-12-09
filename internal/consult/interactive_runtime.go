package consult

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/harness"
	claudeharness "github.com/blackpaw-studio/leo/internal/harness/claude"
	"github.com/blackpaw-studio/leo/internal/harness/codex"
	"github.com/blackpaw-studio/leo/internal/leomcp"
	sessionid "github.com/blackpaw-studio/leo/internal/session"
	"github.com/blackpaw-studio/leo/internal/tmux"
)

const interactiveCommandTimeout = 5 * time.Second
const interactiveWaitDelay = 100 * time.Millisecond
const defaultStartupTimeout = 60 * time.Second
const defaultStartupPollInterval = 500 * time.Millisecond

// claudeArgvPromptLimit mirrors claudeharness.ArgvPromptLimit for callers in
// this package (interactive.go) that don't otherwise import the harness/claude
// package. See claudeharness.ArgvPromptLimit for the full derivation.
const claudeArgvPromptLimit = claudeharness.ArgvPromptLimit

// claudeDeliversPromptViaArgv reports whether an opening brief of this size
// is delivered via claude's launch-time argv (as a $(cat <brief file>)
// command substitution — see claudeBriefArgvWord) rather than a tmux paste.
// Both interactive_runtime.go (building the launch spec) and interactive.go
// (arming turn 1 before Launch, and later deciding whether injectOpening has
// anything left to do) must agree on this, so it is one pure function shared
// by both.
func claudeDeliversPromptViaArgv(harnessName, prompt string) bool {
	return harnessName == "claude" && claudeharness.DeliversPromptViaArgv(prompt)
}

// claudeBriefArgvWord is the shell text placed in claude's launch-argv
// positional slot when claudeDeliversPromptViaArgv is true. See
// claudeharness.BriefArgvWord for the full derivation. It deliberately
// bypasses the per-word shellQuote pass in Launch (single quotes would
// disable the "$(...)" expansion entirely).
func claudeBriefArgvWord(path string) string {
	return claudeharness.BriefArgvWord(path)
}

// dispatchBriefPath is dispatch id's opening-brief file path ("" if
// unusable).
func dispatchBriefPath(homePath, id string) string {
	return claudeharness.DispatchBriefPath(homePath, id)
}

// writePrivateBrief writes brief to path, creating its directory as needed.
// The brief can carry orchestrator- or user-authored task instructions, so
// both the directory and the file are owner-only. See
// claudeharness.WritePrivateBrief for the full implementation.
func writePrivateBrief(path, brief string) error {
	return claudeharness.WritePrivateBrief(path, brief)
}

// ErrNotReady means a new harness pane did not render an empty composer before
// the bounded opening-injection wait elapsed.
type ErrNotReady struct{ Screen string }

func (e *ErrNotReady) Error() string {
	if e.Screen == "" {
		return "interactive composer not ready"
	}
	return "interactive composer not ready: " + e.Screen
}

// TmuxInteractiveRuntime is the deliberately small bridge between the
// dispatch state machine and a harness TUI in Leo's tmux server.
type TmuxInteractiveRuntime struct {
	// Env expands variables in environment values; the zero value reads the
	// daemon's own process environment.
	Env                  config.Expander
	configPath           string
	config               func() (*config.Config, error)
	resolveCallerSession func(string) (string, bool)
	tmuxPath, leoPath    string
	// AgentTokenFile resolves the 0600 file holding the daemon's agent bearer
	// token for cfg. The token reaches a child only by its pane's shell
	// reading this file (see launchCommandWords): tmux -e flags and the pane
	// command string are both argv, visible in ps. A nil func, an empty path
	// or a disabled web listener leaves the child local-only.
	AgentTokenFile func(*config.Config) string
	// LeoMCP is the leo binary interactive dispatches launch as their leo
	// MCP server. The zero value runs the bare "leo" from PATH.
	LeoMCP              leomcp.Server
	ExecCommandContext  func(context.Context, string, ...string) *exec.Cmd
	Timeout             time.Duration
	now                 func() time.Time // nil reads the wall clock
	StartupTimeout      time.Duration
	StartupPollInterval time.Duration
	mu                  sync.RWMutex
	classifiers         map[string]tmux.ComposerClassifier
	placements          map[string]string
	bridge              InteractiveBridge
	bridged             map[string]*bridgedDispatch // by dispatch id
}

type PanePresence uint8

const (
	PaneAbsent PanePresence = iota
	PanePresentAlive
	PanePresentDead
)

type panePresenceRuntime interface {
	PanePresence(string) (PanePresence, error)
}

func NewInteractiveRuntime(cfgPath string, cfg func() (*config.Config, error), resolveCallerSession func(caller string) (session string, ok bool), tmuxPath, leoPath string) *TmuxInteractiveRuntime {
	return &TmuxInteractiveRuntime{configPath: cfgPath, config: cfg, resolveCallerSession: resolveCallerSession, tmuxPath: tmuxPath, leoPath: leoPath, ExecCommandContext: exec.CommandContext, Timeout: interactiveCommandTimeout}
}

func (r *TmuxInteractiveRuntime) Launch(ctx context.Context, req LaunchRequest) (string, string, error) {
	cfg, err := r.config()
	if err != nil {
		return "", "", fmt.Errorf("load config: %w", err)
	}
	tmpl, ok := cfg.Templates[req.Template]
	if !ok {
		return "", "", fmt.Errorf("unknown template %q", req.Template)
	}
	if req.Model == "" {
		req.Model = cfg.TemplateModel(tmpl)
	}
	h, err := harness.Get(cfg.TemplateHarness(tmpl))
	if err != nil {
		return "", "", err
	}
	opts, err := h.DecodeOptions(cfg.TemplateHarnessOptions(tmpl))
	if err != nil {
		return "", "", err
	}
	tmplEnv, err := cfg.DispatchEnv(tmpl, req.Environments, r.Env)
	if err != nil {
		return "", "", fmt.Errorf("template %q: %w", req.Template, err)
	}
	childEnv := leomcp.DispatchChildEnv(cfg, tmpl, req.ID)
	if claudeOpts, ok := opts.(claudeharness.Options); ok && req.Dispatched {
		var warnings []string
		opts, warnings = resolveClaudeDispatchOptions(cfg, tmpl, "dispatch", claudeOpts, tmplEnv, r.LeoMCP, req.AdditionalMCPServers)
		logDispatchWarnings(req.ID, req.Template, warnings)
	} else if req.Dispatched {
		opts = withLeoMCPBridge(opts, r.LeoMCP, tmpl, childEnv)
	}
	opts = withRunIdentity(opts, req.ID)
	paneLaunched := false
	spec := harness.LaunchSpec{Kind: harness.KindAgent, Name: req.Name, Model: req.Model, Effort: req.Effort, MaxTurns: cfg.TemplateMaxTurns(tmpl), Workspace: req.Cwd, Options: opts, Dispatched: req.Dispatched, ReadOnly: req.ReadOnly, Env: tmplEnv}
	if spec.ReadOnly != nil && !harness.SupportsReadOnlySandbox(h) {
		return "", "", fmt.Errorf("harness %q has no enforceable read-only sandbox for this read-granted run", h.Name())
	}
	// Claude delivers the opening brief as a launch-time argv positional
	// instead of a tmux paste: a pasted brief arrives wrapped as
	// <pasted_content>, which the model can refuse as untrusted (see
	// injectOpening in interactive.go). Other harnesses, and an oversized
	// claude brief, keep injecting the opening turn once the pane's composer
	// is ready. spec.Prompt is deliberately left unset here: the brief goes
	// to a private file instead, and the launch command below embeds only a
	// $(cat ...) command substitution referencing it (see
	// claudeArgvPromptLimit for why).
	// A claude new enough for mods may instead carry the opening over the
	// leo bridge (see queueBridgedOpening). The brief file is written all
	// the same: the legacy relaunch, if the mod never connects, reads it.
	bridgePlan, bridged := r.planDispatchBridge(ctx, h.Name(), h.Binary(), req.ID)
	var briefPath string
	if claudeDeliversPromptViaArgv(h.Name(), req.Prompt) {
		briefPath = dispatchBriefPath(cfg.HomePath, req.ID)
		if err := writePrivateBrief(briefPath, req.Prompt); err != nil {
			return "", "", fmt.Errorf("claude: %w", err)
		}
	}
	if claudeOpts, ok := spec.Options.(claudeharness.Options); ok && claudeOpts.StrictMCPConfigPrivate {
		// Written fresh for this launch; ReleaseRunFiles removes it, and a
		// launch that fails here removes it itself.
		mcpPath := dispatchMCPConfigPath(cfg.HomePath, req.ID)
		materialized, err := claudeharness.MaterializeStrictMCPConfig(claudeOpts, mcpPath)
		if err != nil {
			return "", "", fmt.Errorf("claude: writing the MCP config: %w", err)
		}
		spec.Options = materialized
		defer func() {
			if !paneLaunched {
				removeIfExists(mcpPath, "mcp config", req.ID)
			}
		}()
	}
	args, err := h.Args(spec)
	if err != nil {
		return "", "", err
	}
	hooker, ok := h.(harness.TurnHooker)
	if !ok {
		return "", "", fmt.Errorf("harness %q does not support interactive turn hooks", h.Name())
	}
	hooks, err := hooker.TurnHooks([]string{r.leoPath, "--config", r.configPath, "dispatch", "report"})
	if err != nil {
		return "", "", err
	}
	if h.Name() == "claude" {
		// Permission prompts go to the orchestrator (see
		// Dispatcher.RequestPermission) before they ever show in the pane.
		permission, err := claudeharness.PermissionHooks([]string{r.leoPath, "--config", r.configPath, "dispatch", "permission"}, cfg.DispatchApprovalTimeout())
		if err != nil {
			return "", "", err
		}
		hooks = append(hooks, permission...)
		// A long foreground tool call sends no hooks of its own; its start
		// and end keep the run from reading stalled meanwhile.
		tools, err := claudeharness.ToolActivityHooks([]string{r.leoPath, "--config", r.configPath, "dispatch", "report"})
		if err != nil {
			return "", "", err
		}
		hooks = append(hooks, tools...)
	}
	args, err = claudeharness.MergeSettingsArgs(args, hooks, claudeharness.MergeOptions{BaseDir: req.Cwd, SpillPath: dispatchSpillPath(cfg.HomePath, req.ID)})
	if err != nil {
		return "", "", err
	}
	if req.ResumeSessionID != "" {
		// A reopen resumes the run's own session; there is no fallback to a
		// fresh one. The bridge's legacy relaunch reuses these args too.
		resumer, ok := h.(harness.InteractiveResumer)
		if !ok {
			return "", "", fmt.Errorf("harness %q cannot resume an interactive session", h.Name())
		}
		args = resumer.InteractiveResumeArgs(args, req.ResumeSessionID)
	}
	env, err := h.Env(spec)
	if err != nil {
		return "", "", err
	}
	if env == nil {
		env = map[string]string{}
	}
	for k, v := range tmplEnv {
		env[k] = v
	}
	if h.Name() == "codex" {
		// Export the resolved home so the TUI and the prepared hooks/trust
		// files agree even when HOME is overridden.
		env["CODEX_HOME"] = codex.CodexHome(env)
	}
	if p, ok := h.(harness.InteractivePreparer); ok {
		if err := p.PrepareInteractive(env, req.Cwd, r.leoPath); err != nil {
			return "", "", err
		}
	}
	if h.Name() == "codex" {
		if err := codex.EnsureWorkspaceTrusted(codex.CodexHome(env), req.Cwd); err != nil {
			return "", "", err
		}
	}
	// The pane splits inside the caller's tmux session, whose session env
	// shows through for any key not given here. Every key leo itself could
	// have put there that this child does not set gets the daemon's own
	// value (or blank), exactly what a headless child starts from.
	for _, k := range cfg.EnvironmentKeys() {
		if _, ok := env[k]; !ok {
			env[k] = os.Getenv(k)
		}
	}
	// The leo MCP env is leo's: applied over any template env, and the token
	// is stripped from the tmux -e set entirely (it rides tokenFile instead).
	env = leomcp.WithoutReservedMap(env)
	for _, k := range leomcp.ReservedEnv {
		// Set empty rather than left out: tmux's global environment would
		// otherwise show through for anything the child is not given.
		env[k] = ""
	}
	for k, v := range childEnv {
		env[k] = v
	}
	env["LEO_CONFIG"] = r.configPath
	delete(env, leomcp.EnvAPIToken) // rides tokenFile, never a tmux -e (argv) flag
	tokenFile := ""
	if r.AgentTokenFile != nil && cfg.Web.Enabled {
		tokenFile = r.AgentTokenFile(cfg)
	}
	for _, k := range bridgeEnvKeys {
		env[k] = ""
	}
	session := ""
	if r.resolveCallerSession != nil && req.Caller != "" && !req.Placement.Background {
		if candidate, live := r.resolveCallerSession(req.Caller); live && r.run(ctx, "has-session", "-t", tmux.Target(candidate)) == nil {
			session = candidate
		}
	}
	if session == "" {
		session = dispatchViewerSession
		if err := r.ensureDispatchSession(ctx); err != nil {
			return "", "", err
		}
	}
	label := viewerWindowName(Record{ID: req.ID, Name: req.Name, Template: req.Template})
	words := launchCommandWords(req.ID, h.Binary(), args, tokenFile)
	if briefPath != "" {
		// Appended after the per-word shellQuote pass on purpose: shellQuote
		// wraps its input in single quotes, which would disable the
		// "$(...)" expansion this word depends on (see claudeBriefArgvWord).
		words = append(words, claudeBriefArgvWord(briefPath))
	}
	var bd *bridgedDispatch
	if bridged {
		// The relaunch is a new claude: a fresh one is pinned to a session id
		// of its own, so the killed bridged claude's late hooks can be told
		// from its. A resume relaunch keeps the run's session.
		respawnSession, respawnWords := "", words
		if req.ResumeSessionID == "" {
			respawnSession = sessionid.NewID()
			respawnWords = launchCommandWords(req.ID, h.Binary(), append(slices.Clone(args), h.SessionArgs(harness.SessionState{Mode: harness.SessionPinned, ID: respawnSession})...), tokenFile)
			if briefPath != "" {
				respawnWords = append(respawnWords, claudeBriefArgvWord(briefPath))
			}
		}
		bd = &bridgedDispatch{
			id: req.ID, key: bridgePlan.Key, launch: bridgePlan.Launch, caller: req.Caller,
			respawn:        append([]string{"-c", req.Cwd}, append(envArgs(env), strings.Join(respawnWords, " "))...),
			respawnSession: respawnSession,
			legacyPaste:    briefPath == "" && req.Prompt != "",
		}
		if r.queueBridgedOpening(bd, req.Prompt) {
			words = launchCommandWords(req.ID, h.Binary(), bridgePlan.Args(args), tokenFile)
			for k, v := range bridgePlan.Env {
				env[k] = v
			}
		} else {
			bd = nil
		}
	}
	launched := false
	defer func() {
		if bd != nil && !launched {
			r.releaseBridge(req.ID)
		}
	}()
	argv := []string{"new-window", "-d", "-P", "-F", "#{pane_id}", "-t", tmux.Target(session), "-n", label, "-c", req.Cwd}
	if req.Placement.Kind == "split" {
		argv = []string{"split-window", "-d", "-P", "-F", "#{pane_id}", "-t", req.Placement.Target, "-c", req.Cwd}
		// See consult.Viewer.openSplit: a pane-scoped remain-on-exit set
		// after split-window races a fast-exiting process closing the pane
		// first. Cover the gap at window scope, then narrow to the new
		// pane and unset the window-level option once it is in place.
		_ = r.run(ctx, "set-window-option", "-t", req.CallerWindowID, "remain-on-exit", "on")
	}
	argv = append(argv, envArgs(env)...)
	argv = append(argv, strings.Join(words, " "))
	out, err := r.output(ctx, argv...)
	if err != nil && req.Placement.Kind == "split" {
		// The split attempt already set window-scoped remain-on-exit; the
		// fallback below no longer runs the "== split" cleanup block, so
		// unset it here to avoid leaving it on the caller's window.
		_ = r.run(ctx, "set-window-option", "-u", "-t", req.CallerWindowID, "remain-on-exit")
		argv = []string{"new-window", "-d", "-P", "-F", "#{pane_id}", "-t", tmux.Target(session), "-n", label, "-c", req.Cwd}
		argv = append(argv, envArgs(env)...)
		argv = append(argv, strings.Join(words, " "))
		out, err = r.output(ctx, argv...)
		if err == nil {
			req.Placement.Kind = "window"
		}
	}
	if err != nil {
		return "", "", fmt.Errorf("launch interactive pane: %w", err)
	}
	pane := strings.TrimSpace(string(out))
	if pane == "" {
		if req.Placement.Kind == "split" {
			_ = r.run(ctx, "set-window-option", "-u", "-t", req.CallerWindowID, "remain-on-exit")
		}
		return "", "", fmt.Errorf("tmux returned no pane id")
	}
	if req.Placement.Kind == "split" {
		_ = r.run(ctx, "select-pane", "-t", pane, "-T", label)
		_ = r.run(ctx, "set-option", "-p", "-t", pane, "remain-on-exit", "on")
		_ = r.run(ctx, "set-window-option", "-u", "-t", req.CallerWindowID, "remain-on-exit")
		_ = r.run(ctx, "set-option", "-w", "-t", req.CallerWindowID, "main-pane-height", fmt.Sprintf("%d%%", req.Placement.MainPaneHeight))
		_ = r.run(ctx, "select-layout", "-t", req.CallerWindowID, "main-horizontal")
	}
	r.AdoptPane(pane, h.Name(), req.Placement.Kind)
	launched = true
	paneLaunched = true
	if bd != nil {
		r.bridgeLaunched(req.ID, pane)
		r.tagLaunch(ctx, req.ID, pane, bd.launch)
	}
	return pane, label, nil
}

// launchCommandWords is the shell command a dispatch pane runs:
//
//	export LEO_API_TOKEN="$(cat <tokenFile>)"; exec env LEO_DISPATCH_ID=<id> <binary> <args...>
//
// The token is a shell assignment rather than an `env VAR=value` word, so it
// is never argv of any process (env's own included, which ps would show before
// it execs): the pane's shell reads it from the 0600 file and exports it, and
// the secret itself never enters this ps-visible command string. A missing or
// unreadable file expands to an empty token and the child's leo MCP server
// runs local-only; with no tokenFile any token inherited from tmux's global
// environment is unset. `env LEO_DISPATCH_ID=<id>` stays adjacent for
// startCommandHasDispatchID. The prefix bypasses per-word quoting, which
// would disable the substitution.
func launchCommandWords(id, binary string, args []string, tokenFile string) []string {
	token := "unset " + leomcp.EnvAPIToken + ";"
	if tokenFile != "" {
		token = "export " + leomcp.EnvAPIToken + `="$(cat ` + shellQuote(tokenFile) + ` 2>/dev/null)";`
	}
	words := []string{token, "exec", shellQuote("env"), shellQuote(dispatchIDEnv + "=" + id), shellQuote(binary)}
	for _, arg := range args {
		words = append(words, shellQuote(arg))
	}
	return words
}

// envArgs renders env as tmux -e flags in key order.
func envArgs(env map[string]string) []string {
	out := make([]string, 0, 2*len(env))
	for _, k := range sortedKeys(env) {
		out = append(out, "-e", k+"="+env[k])
	}
	return out
}

func (r *TmuxInteractiveRuntime) ViewerKind(pane string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.placements[pane]
}

// Inject delivers a follow-up. A dispatch whose bridge is live gets it over
// the bridge (see deliverOverBridge); any other pane, or a bridged one whose
// mod is not connected, gets a tmux paste.
func (r *TmuxInteractiveRuntime) Inject(ctx context.Context, paneID, text string, arm func() error) error {
	d, hub, live := r.liveBridge(paneID)
	if live {
		return deliverOverBridge(ctx, hub, d, r.bridgeWiring().sendTimeout(), text, arm)
	}
	if d.key != "" && !d.fellBack {
		fmt.Fprintf(os.Stderr, "dispatch %s: leo bridge not connected; pasting the message through tmux\n", d.id)
	}
	return r.inject(ctx, paneID, text, arm)
}

// InjectOpening waits for a fresh harness pane to expose an empty composer.
// Follow-up sends use Inject, which intentionally remains single-shot.
func (r *TmuxInteractiveRuntime) InjectOpening(ctx context.Context, paneID, text string, arm func() error) error {
	timeout := r.StartupTimeout
	if timeout <= 0 {
		timeout = defaultStartupTimeout
	}
	poll := r.StartupPollInterval
	if poll <= 0 {
		poll = defaultStartupPollInterval
	}
	readyCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	last := ""
	for {
		capture, err := r.output(readyCtx, "capture-pane", "-p", "-t", paneID)
		if err == nil {
			last = string(capture)
			if r.classifier(paneID)(last) == tmux.ComposerEmpty {
				return r.inject(ctx, paneID, text, arm)
			}
		}
		wait := time.NewTimer(poll)
		select {
		case <-readyCtx.Done():
			wait.Stop()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return &ErrNotReady{Screen: lastNonEmptyLines(last, 3)}
		case <-wait.C:
		}
	}
}

// Steer hands text to a pane whose turn is running. A dispatch whose bridge
// is live gets the mod's steer command, which the mod acks (acked). One
// whose bridge owns its reports but is down right now is refused as
// transient: a paste's submit would never be reported, so its ack could not
// be seen. Any other pane gets a paste into its busy-but-empty composer,
// acked later by the session's submit; a draft refuses it.
func (r *TmuxInteractiveRuntime) Steer(ctx context.Context, paneID, text string, arm func() error) (bool, error) {
	d, hub, live := r.liveBridge(paneID)
	if live {
		if err := steerOverBridge(ctx, hub, d, r.bridgeWiring().sendTimeout(), text, arm); err != nil {
			return false, err
		}
		return true, nil
	}
	if d.key != "" && r.BridgeOwnsReports(d.id) {
		return false, errors.New("the leo bridge is not connected; wait and retry")
	}
	err := r.inject(ctx, paneID, text, arm, tmux.AllowBusyEmpty())
	if errors.Is(err, tmux.ErrComposerBusy) {
		return false, fmt.Errorf("composer holds a draft; wait and retry: %w", err)
	}
	return false, err
}

func (r *TmuxInteractiveRuntime) inject(ctx context.Context, paneID, text string, arm func() error, opts ...tmux.InjectOption) error {
	command := func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		return r.commandArgs(ctx, args...)
	}
	err := tmux.InjectIntoWith(ctx, r.tmuxPath, paneID, r.classifier(paneID), text, arm, tmux.CommandFunc(command), opts...)
	if errors.Is(err, tmux.ErrComposerBusy) || errors.Is(err, tmux.ErrComposerUnknown) {
		return r.describeRejection(ctx, paneID, err)
	}
	return err
}

// paneDetailFormat names a pane by id, tty and where it is now, which is what
// a human needs to find it after it was moved.
const paneDetailFormat = "#{pane_id}\t#{pane_tty}\t#{session_name}:#{window_index}"

// describeRejection adds the pane's tty and current location to a composer
// rejection. It runs only on the reject path, so a delivered send's argv is
// unchanged; a pane tmux can no longer describe keeps the bare rejection.
func (r *TmuxInteractiveRuntime) describeRejection(ctx context.Context, paneID string, rejection error) error {
	out, err := r.output(ctx, "display-message", "-p", "-t", paneID, paneDetailFormat)
	if err != nil {
		return rejection
	}
	f := strings.Split(strings.TrimSpace(string(out)), "\t")
	if len(f) != 3 || f[0] != paneID {
		return rejection
	}
	return fmt.Errorf("%w: pane %s (tty %s) in %s", rejection, f[0], f[1], f[2])
}
func (r *TmuxInteractiveRuntime) Alive(paneID string) bool {
	presence, _ := r.PanePresence(paneID)
	return presence == PanePresentAlive
}
func (r *TmuxInteractiveRuntime) PaneAlive(paneID string) (bool, error) {
	presence, err := r.PanePresence(paneID)
	return presence == PanePresentAlive, err
}
func (r *TmuxInteractiveRuntime) PanePresence(paneID string) (PanePresence, error) {
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = interactiveCommandTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := r.command(ctx, "list-panes", "-t", paneID, "-F", "#{pane_id}\t#{pane_dead}").CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && strings.Contains(strings.ToLower(string(out)), "can't find pane") {
			return PaneAbsent, nil
		}
		return PaneAbsent, fmt.Errorf("probe tmux pane %q: %w: %s", paneID, err, strings.TrimSpace(string(out)))
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != paneID {
			continue
		}
		if fields[1] == "1" {
			return PanePresentDead, nil
		}
		return PanePresentAlive, nil
	}
	return PaneAbsent, nil
}
func (r *TmuxInteractiveRuntime) Kill(paneID string) error {
	err := r.run(context.Background(), "kill-pane", "-t", paneID)
	if err == nil {
		r.mu.Lock()
		delete(r.classifiers, paneID)
		delete(r.placements, paneID)
		r.mu.Unlock()
		if d, ok := r.bridgedByPane(paneID); ok {
			r.releaseBridge(d.id)
		}
	}
	return err
}
func (r *TmuxInteractiveRuntime) ReapplyLayout(target string) error {
	if target == "" {
		return nil
	}
	return r.run(context.Background(), "select-layout", "-t", target, "main-horizontal")
}
func (r *TmuxInteractiveRuntime) SessionAlive(session string) (bool, error) {
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = interactiveCommandTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := r.command(ctx, "has-session", "-t", session).CombinedOutput()
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && strings.Contains(strings.ToLower(string(out)), "can't find session") {
		return false, nil
	}
	return false, fmt.Errorf("probe tmux session %q: %w: %s", session, err, strings.TrimSpace(string(out)))
}
func (r *TmuxInteractiveRuntime) ViewerOverrides(ctx context.Context, session string) ViewerOverrides {
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = interactiveCommandTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return ReadViewerSessionOverrides(ctx, r.tmuxPath, session, func(ctx context.Context, name string, args ...string) *exec.Cmd {
		cmd := r.ExecCommandContext(ctx, name, args...)
		cmd.WaitDelay = interactiveWaitDelay
		return cmd
	})
}
func (r *TmuxInteractiveRuntime) FindPaneByDispatchID(windowID, dispatchID string) (string, error) {
	out, err := r.output(context.Background(), "list-panes", "-t", windowID, "-F", "#{pane_id}\t#{pane_start_command}")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.SplitN(line, "\t", 2)
		if len(fields) == 2 && startCommandHasDispatchID(fields[1], dispatchID) {
			return fields[0], nil
		}
	}
	return "", nil
}

func startCommandHasDispatchID(command, dispatchID string) bool {
	words := shellCommandWords(command)
	// tmux 3.6 prints a one-string start command as a single quoted word:
	// the launch's own words are inside it.
	if len(words) == 1 {
		words = shellCommandWords(words[0])
	}
	for i, word := range words {
		if word == dispatchIDEnv+"="+dispatchID && i > 0 && filepath.Base(words[i-1]) == "env" {
			return true
		}
		if i+2 < len(words) && word == "dispatch" && words[i+1] == "watch" && words[i+2] == dispatchID {
			return true
		}
	}
	return false
}

func shellCommandWords(command string) []string {
	var words []string
	var word strings.Builder
	var quote rune
	escaped := false
	flush := func() {
		if word.Len() > 0 {
			words = append(words, word.String())
			word.Reset()
		}
	}
	for _, r := range command {
		if escaped {
			word.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				word.WriteRune(r)
			}
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			continue
		}
		if r == ' ' || r == '\t' || r == '\n' {
			flush()
			continue
		}
		word.WriteRune(r)
	}
	flush()
	return words
}
func (r *TmuxInteractiveRuntime) ComposerEmpty(paneID string) bool {
	out, err := r.output(context.Background(), "capture-pane", "-p", "-t", paneID)
	return err == nil && r.classifier(paneID)(string(out)) == tmux.ComposerEmpty
}
func (r *TmuxInteractiveRuntime) classifier(pane string) tmux.ComposerClassifier {
	r.mu.RLock()
	classify := r.classifiers[pane]
	r.mu.RUnlock()
	if classify == nil {
		return tmux.ClaudeComposerClassifier
	}
	return classify
}
func (r *TmuxInteractiveRuntime) command(ctx context.Context, args ...string) *exec.Cmd {
	return r.commandArgs(ctx, tmux.Args(args...)...)
}

func (r *TmuxInteractiveRuntime) commandArgs(ctx context.Context, args ...string) *exec.Cmd {
	cmd := r.ExecCommandContext(ctx, r.tmuxPath, args...)
	cmd.WaitDelay = interactiveWaitDelay
	return cmd
}

func lastNonEmptyLines(capture string, limit int) string {
	lines := strings.Split(capture, "\n")
	nonEmpty := make([]string, 0, limit)
	for i := len(lines) - 1; i >= 0 && len(nonEmpty) < limit; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			nonEmpty = append(nonEmpty, line)
		}
	}
	for left, right := 0, len(nonEmpty)-1; left < right; left, right = left+1, right-1 {
		nonEmpty[left], nonEmpty[right] = nonEmpty[right], nonEmpty[left]
	}
	return strings.Join(nonEmpty, "\n")
}
func (r *TmuxInteractiveRuntime) run(ctx context.Context, args ...string) error {
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = interactiveCommandTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return r.command(cctx, args...).Run()
}
func (r *TmuxInteractiveRuntime) output(ctx context.Context, args ...string) ([]byte, error) {
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = interactiveCommandTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return r.command(cctx, args...).Output()
}
func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// HidePane breaks pane out of its window into a detached window named name
// in the pane's own session and returns the new window's id. from is where the
// caller probed the pane: tmux breaks it out only while it is still there, and
// ErrPaneMoved says it was not. The session is named explicitly: an untargeted
// break-pane lands in tmux's most recently used session, not the pane's.
func (r *TmuxInteractiveRuntime) HidePane(ctx context.Context, pane, name string, from PaneLocation) (string, error) {
	window, err := r.guardedMove(ctx, pane, from, nil,
		"break-pane", "-d", "-P", "-F", "#{window_id}", "-s", paneRef(pane, from), "-t", from.SessionID+":", "-n", name)
	if err != nil {
		return "", fmt.Errorf("break pane %s out: %w", pane, err)
	}
	return window, nil
}

// ShowPane joins pane back below targetPane, the same split a launch makes,
// and re-tiles window. from is where the caller probed the pane: tmux joins it
// only while it is still there and its window is linked nowhere else (join-pane
// empties the window, which would end the attach of an `leo dispatch attach`
// that linked it); ErrPaneMoved says one of those no longer held.
func (r *TmuxInteractiveRuntime) ShowPane(ctx context.Context, pane, targetPane, window string, from PaneLocation) error {
	if _, err := r.guardedMove(ctx, pane, from, []string{windowUnlinked()},
		"join-pane", "-d", "-v", "-s", paneRef(pane, from), "-t", targetPane); err != nil {
		return fmt.Errorf("join pane %s below %s: %w", pane, targetPane, err)
	}
	_ = r.run(ctx, "select-layout", "-t", window, "main-horizontal")
	return nil
}
