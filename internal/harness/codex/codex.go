// Package codex adapts leo's harness-neutral LaunchSpec to the OpenAI Codex
// CLI. Scheduled tasks run one-shot (codex exec --json); supervised
// processes, ephemeral agents, and persistent sessions all drive the
// interactive codex TUI supervised in a leo tmux session (parity with
// claude), via the shared tmuxtui.Driver. Both launch shapes default to
// approval policy "never" (headless exec has no other option; the TUI is
// pinned to it for unattended parity). The single permission knob is
// `permission_mode`, whose approve-for-me value opts out of that pinning in
// favour of codex's automatic approval reviewer — see approvalPolicyArgs.
package codex

import (
	"fmt"

	"github.com/blackpaw-studio/leo/internal/harness"
	"github.com/blackpaw-studio/leo/internal/harness/tmuxtui"
	"github.com/blackpaw-studio/leo/internal/tmux"
)

// Codex is the OpenAI Codex adapter.
type Codex struct{}

func init() { harness.Register(Codex{}) }

func (Codex) Name() string   { return "codex" }
func (Codex) Binary() string { return "codex" }

// ValidateModel is a format check only: codex model names are validated
// server-side (invalid ones fail the run with a model_not_found error).
func (Codex) ValidateModel(model string) error {
	return harness.ValidateModelFormat(model)
}

func (Codex) ValidateEffort(effort string) error {
	switch effort {
	case "", "minimal", "low", "medium", "high", "xhigh":
		return nil
	default:
		return fmt.Errorf("%q is not valid (use minimal, low, medium, high, or xhigh)", effort)
	}
}

func (Codex) SupportsChannels() bool { return false }

// SupportsKind: scheduled tasks run one-shot; ephemeral agents and
// persistent sessions all drive the codex TUI in tmux.
func (Codex) SupportsKind(k harness.Kind) bool {
	return k == harness.KindTask || k == harness.KindAgent
}

// Driver: the shared tmuxtui driver, wired with codex's readiness-probe
// marker, trust pre-launch hook, resume-argv refresher, and quick-exit
// recovery.
func (Codex) Driver() harness.SessionDriver {
	return tmuxtui.New(tmuxtui.Config{
		Probe:         tmux.Profile{Marker: "› ", Classify: tmux.ProbeClassifier("› ")},
		RecoverFn:     recoverQuickExitArgs,
		PreLaunchFn:   ensureWorkspaceTrusted,
		RefreshArgsFn: refreshSessionArgs,
		DiscoverIDFn:  discoverSessionID,
		AttentionFn:   attentionLaunch,
	})
}

// AppServerEnv marks a launch that runs behind its own codex app-server. It
// travels as env, not argv, so Args is the same in both modes while the agent
// record and StaleAgents still see the setting. It is leo's alone: a value
// left in a stored env must not outlive the option.
const AppServerEnv = "LEO_CODEX_APP_SERVER"

// Env is nil unless a supervised agent has app_server on; dispatches and
// headless runs ignore the option. Auth (CODEX_API_KEY or ambient login state)
// is the caller's/user's concern.
func (Codex) Env(spec harness.LaunchSpec) (map[string]string, error) {
	opts, _ := spec.Options.(Options)
	if !opts.AppServer || spec.Kind != harness.KindAgent || spec.Dispatched {
		return nil, nil
	}
	return map[string]string{AppServerEnv: "1"}, nil
}

// SessionArgs renders the resume subcommand tokens. Args() places them
// between the flags and the positional prompt; codex has no flag-style
// session selection and cannot pin a fresh session ID.
func (Codex) SessionArgs(s harness.SessionState) []string {
	if s.Mode == harness.SessionResume {
		return []string{"resume", s.ID}
	}
	return nil
}

func (c Codex) Args(spec harness.LaunchSpec) ([]string, error) {
	opts, ok := spec.Options.(Options)
	if !ok {
		return nil, fmt.Errorf("codex: spec.Options is %T, want codex.Options", spec.Options)
	}
	if len(spec.Channels) > 0 || len(spec.DevChannels) > 0 {
		return nil, fmt.Errorf("codex: channel plugins are not supported; use leo's MCP tools for messaging")
	}
	if spec.Session.Mode == harness.SessionPinned {
		return nil, fmt.Errorf("codex: cannot start a session with a pre-issued ID")
	}

	if spec.Kind == harness.KindTask {
		// --skip-git-repo-check always: leo workspaces are leo-managed
		// directories, frequently not git repos, and codex refuses to run in
		// them otherwise.
		args := []string{"exec", "--json", "--skip-git-repo-check"}
		if spec.Model != "" {
			args = append(args, "--model", spec.Model)
		}
		if spec.Effort != "" {
			args = append(args, "-c", "model_reasoning_effort="+tomlString(spec.Effort))
		}
		args = append(args, execPermissionArgs(readOnlyMode(spec, opts.PermissionMode))...)
		args = append(args, developerInstructionsArgs(spec.SystemContext)...)
		args = append(args, dispatchedArgs(spec.Dispatched)...)
		args = append(args, writableRootsArgs(spec)...)
		args = append(args, shellEnvPolicyArgs()...)
		args = append(args, opts.LeoMCP.configArgs()...)
		args = append(args, c.SessionArgs(spec.Session)...)
		return append(args, spec.Prompt), nil
	}

	// Interactive TUI argv. Resume tokens are added by the supervisor via
	// RefreshSessionArgs once a session id is discovered; the opening
	// prompt is injected by the driver's Start.
	mode := readOnlyMode(spec, opts.PermissionMode)
	args := approvalPolicyArgs(mode)
	if spec.Model != "" {
		args = append(args, "--model", spec.Model)
	}
	if spec.Effort != "" {
		args = append(args, "-c", "model_reasoning_effort="+tomlString(spec.Effort))
	}
	args = append(args, sandboxArgs(mode)...)
	args = append(args, developerInstructionsArgs(spec.SystemContext)...)
	args = append(args, dispatchedArgs(spec.Dispatched)...)
	args = append(args, writableRootsArgs(spec)...)
	args = append(args, shellEnvPolicyArgs()...)
	return append(args, opts.LeoMCP.configArgs()...), nil
}

// shellEnvPolicyArgs keeps TMUX and TMUX_PANE out of the shell commands codex
// runs. Agents run in panes of leo's tmux server, so a bare `tmux kill-server`
// in an agent shell would otherwise target that server. The names are exact:
// TMUX_TMPDIR survives, and MCP servers (which codex builds from its own
// defaults plus env_vars) are unaffected. It replaces any
// shell_environment_policy.exclude in the user's config.toml for leo launches.
func shellEnvPolicyArgs() []string {
	return []string{"-c", "shell_environment_policy.exclude=" + tomlStringArray([]string{"TMUX", "TMUX_PANE"})}
}

func dispatchedArgs(dispatched bool) []string {
	if !dispatched {
		return nil
	}
	return []string{"-c", "features.multi_agent=false"}
}

// developerInstructionsArgs renders Leo's harness-neutral system-context
// addendum via codex's additive `developer_instructions` config override
// (supplements, rather than replaces, codex's built-in instructions — unlike
// model_instructions_file, which replaces them). Empty spec.SystemContext
// omits the flag entirely.
func developerInstructionsArgs(systemContext string) []string {
	if systemContext == "" {
		return nil
	}
	return []string{"-c", "developer_instructions=" + tomlString(systemContext)}
}

// sandboxArgs renders the --sandbox flag. An unset preset leaves codex on
// its default (read-only); approve-for-me contributes nothing here because it
// already implies workspace-write and codex's CLI rejects the two flags
// together.
func sandboxArgs(mode string) []string {
	if mode == "" || mode == permissionModeApproveForMe {
		return nil
	}
	return []string{"--sandbox", mode}
}

// approvalPolicyArgs opens the interactive argv with an approval policy.
// `-a never` keeps an unattended TUI from ever blocking on a human approval
// prompt; approve-for-me is equally non-blocking — its automatic reviewer
// answers escalations itself — and codex rejects the two flags together.
func approvalPolicyArgs(mode string) []string {
	if mode == permissionModeApproveForMe {
		return []string{"--approve-for-me"}
	}
	return []string{"-a", "never"}
}

// execPermissionArgs renders the whole preset for headless exec, which has no
// --ask-for-approval flag at all (it is always "never"), so the preset
// reduces to a single flag.
func execPermissionArgs(mode string) []string {
	if mode == permissionModeApproveForMe {
		return []string{"--approve-for-me"}
	}
	return sandboxArgs(mode)
}

// InteractiveResumeArgs is args opening with codex's resume subcommand for
// sessionID, replacing any resume prefix already there (the subcommand must
// lead; flags stay valid after it).
func (Codex) InteractiveResumeArgs(args []string, sessionID string) []string {
	return refreshSessionArgs(args, sessionID)
}
