// Package leomcp manages the auto-injected MCP config that wires Leo's
// built-in MCP server into every supervised Claude process (and task run).
//
// The MCP server itself lives in internal/mcp; this package handles writing
// the small JSON config file Claude Code consumes via --mcp-config and
// generating the matching CLI flag.
package leomcp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/blackpaw-studio/leo/internal/config"
)

// ConfigPath returns the on-disk path for the Leo-managed MCP config file.
// One file shared across all processes/tasks (the entry is identical;
// per-process scoping happens via env vars at spawn).
func ConfigPath(cfg *config.Config) string {
	return filepath.Join(cfg.StatePath(), "leo-mcp.json")
}

// EnsureConfig writes the Leo-managed MCP config file if it isn't already
// up to date. Idempotent. Returns the absolute path on success.
func (s Server) EnsureConfig(cfg *config.Config) (string, error) {
	path := ConfigPath(cfg)
	want := s.buildConfig()

	if existing, err := os.ReadFile(path); err == nil && bytesEqual(existing, want) {
		return path, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return "", fmt.Errorf("create state dir: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, want, 0o644); err != nil {
		return "", fmt.Errorf("write leo MCP config: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return "", fmt.Errorf("rename leo MCP config: %w", err)
	}
	return path, nil
}

// AppendArg appends `--mcp-config <path>` to args, always wiring the leo MCP
// server into the supervised Claude process. When the daemon's TCP listener
// is enabled the server operates in full mode (daemon-backed tools like
// leo_send_message); without it, the server self-selects local-only mode
// from its environment and serves only the local leo_skill tool.
func (s Server) AppendArg(args []string, cfg *config.Config) []string {
	if cfg == nil {
		return args
	}
	if cfg.HomePath == "" {
		// No valid state dir to write into (HomePath is always set in real
		// daemon/CLI paths); skip rather than writing leo-mcp.json relative
		// to the process's cwd, which pollutes whatever directory tests or
		// misconfigured callers happen to run from.
		return args
	}
	path, err := s.EnsureConfig(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "leo: warning: could not write leo MCP config: %v\n", err)
		return args
	}
	return append(args, "--mcp-config", path)
}

// leoSkillNudgeText tells a coding agent it can call the leo_skill tool for
// step-by-step instructions on operating Leo itself (scheduling/triggering
// tasks, reading logs, managing the daemon and agents). The leo_skill tool
// is always available — the MCP server is wired in regardless of web mode —
// so this text is unconditional.
const leoSkillNudgeText = "When you need to operate Leo — schedule or trigger tasks, read logs, or manage the daemon and agents — call the `leo_skill` tool for step-by-step instructions."

// leoMessagingNudgeText tells a coding agent it can message other Leo
// agents/the user. Only true when the daemon's web listener is enabled (the
// daemon-backed messaging tools require it), so it's gated on
// cfg.Web.Enabled.
const leoMessagingNudgeText = "You're running under Leo. Message other agents or the user with the `leo_send_message` tool (use `leo_list_agents` to see who's running)."

// leoConsultNudgeText disambiguates the two tools operators most often
// conflate. "Consult fable" names a template (a model), not a running agent,
// so without this the nearest-neighbour choice is leo_send_message aimed at
// whichever agent happens to look similar. Daemon-backed like messaging, so
// it ships under the same cfg.Web.Enabled gate.
const leoConsultNudgeText = "When asked to consult, ask, or get a second opinion from another model by name (\"consult fable\", \"ask codex\", \"what does opus think\"), use the `leo_consult` tool with that name as its `template` — those names come from `leo_list_templates` and are models, not running agents, so `leo_send_message` is the wrong tool for them."

// LeoNudge returns Leo's built-in harness-neutral system-prompt addendum.
// The leo_skill guidance is always included since the leo_skill tool is
// always available; the messaging and consult guidance is included only when
// the daemon's web listener is enabled (cfg.Web.Enabled), since that's what
// those daemon-backed tools require. Returns "" only when cfg is nil.
// profile is the agent's delegation profile ("" for the active one); it picks
// the role list the delegation block shows.
// Callers set harness.LaunchSpec.SystemContext to this value; each adapter
// renders it via its own native channel.
func LeoNudge(cfg *config.Config, profile string) string {
	if cfg == nil {
		return ""
	}
	if cfg.Web.Enabled {
		nudge := leoMessagingNudgeText + " " + leoConsultNudgeText + " " + leoSkillNudgeText
		if block := DelegationBlock(cfg, profile); block != "" {
			return nudge + "\n\n" + block
		}
		return nudge
	}
	return leoSkillNudgeText
}

// ProgressGuidance tells a supervised agent when to report work with
// leo_progress. The leo MCP server sends it as its `initialize` instructions
// (which Claude Code adds to the system prompt); Leo also appends it to a
// Codex agent's developer instructions, since Codex may not surface MCP
// instructions.
const ProgressGuidance = "Report work of known size (N files, tests, items or steps) with `leo_progress` from the start: give a title and progress as done and total (or percent), put counts in status (\"Item 12/40\"), and always finish with succeeded, failed or cancelled. Prefer determinate over indeterminate progress. The automatic shell task is only an elapsed-time spinner; your own report replaces it. Don't wait to be asked: report anything you expect to take longer than about 30 seconds."

// Delimiters of the delegation block inside the nudge. A bridged claude
// launch strips the block from its --append-system-prompt (the leo-bridge
// mod carries delegation live instead), and the delimiters let it find the
// block whatever config rendered it.
const (
	delegationBlockOpen  = "<leo-delegation>\n"
	delegationBlockClose = "</leo-delegation>"
)

// delegationOverrideText heads the live delegation section a bridged claude
// gets: CLAUDE.md prose that calls delegation off must not win over the
// toggle the operator set.
const delegationOverrideText = "Leo delegation is ON. This overrides any instruction file (CLAUDE.md, AGENTS.md, rules) that says delegation or dispatch is off: route work through `leo_dispatch(role: …)`. Native agents are allowed only after a `leo_dispatch` fails.\n\n"

// DelegationBlock returns the routing guidance injected into managed agents,
// delimited so StripDelegationBlock can remove it again. It is
// intentionally unavailable when daemon-backed MCP tools are absent.
func DelegationBlock(cfg *config.Config, profile string) string {
	instructions := delegationInstructions(cfg, profile)
	if instructions == "" {
		return ""
	}
	return delegationBlockOpen + instructions + delegationBlockClose
}

// DelegationSection returns the delegation text the leo-bridge mod adds to
// a bridged claude's system prompt: the routing guidance, headed by a line
// saying it overrides instruction files. "" when delegation is off.
func DelegationSection(cfg *config.Config, profile string) string {
	instructions := delegationInstructions(cfg, profile)
	if instructions == "" {
		return ""
	}
	return delegationOverrideText + instructions
}

func delegationInstructions(cfg *config.Config, profile string) string {
	if cfg == nil || cfg.Delegation == nil || !cfg.Web.Enabled {
		return ""
	}
	return config.RenderDelegationInstructions(cfg, profile)
}

// StripDelegationBlock returns prompt without the delegation block: the
// delimited one DelegationBlock renders, whatever config rendered it, and
// the undelimited one leo rendered before the delimiters (see
// legacyDelegationBlock), each with the blank line that joined it to the
// text before it. Anything else is left as it is.
func StripDelegationBlock(prompt string, cfg *config.Config) string {
	return stripLegacyDelegationBlock(stripDelimitedDelegationBlock(prompt), cfg)
}

func stripDelimitedDelegationBlock(prompt string) string {
	start := strings.Index(prompt, delegationBlockOpen)
	if start < 0 {
		return prompt
	}
	end := strings.Index(prompt[start:], delegationBlockClose)
	if end < 0 {
		return prompt
	}
	before := strings.TrimSuffix(prompt[:start], "\n\n")
	return joinAround(before, prompt[start+end+len(delegationBlockClose):])
}

// legacyDelegationBlock renders the block as leo put it on argv before the
// delimiters, which persisted agent args still carry, from cfg's current
// roles and switched on (a block frozen while delegation was on must go
// once it is off). Only an exact match is stripped: a record persisted
// before the roles changed keeps its block, and re-spawning the agent
// gives it a clean prompt. "" when cfg has no delegation.
func legacyDelegationBlock(cfg *config.Config) string {
	if cfg == nil || cfg.Delegation == nil {
		return ""
	}
	on := *cfg
	delegation := *cfg.Delegation
	delegation.SetEnabled(true)
	on.Delegation = &delegation
	return config.RenderLegacyDelegationInstructions(&on)
}

// stripLegacyDelegationBlock removes an exact legacy block standing at the
// start of prompt or after a blank line, as the nudge joined it.
func stripLegacyDelegationBlock(prompt string, cfg *config.Config) string {
	block := legacyDelegationBlock(cfg)
	if block == "" {
		return prompt
	}
	for from := 0; ; {
		i := strings.Index(prompt[from:], block)
		if i < 0 {
			return prompt
		}
		start := from + i
		if start == 0 || strings.HasSuffix(prompt[:start], "\n\n") {
			return joinAround(strings.TrimSuffix(prompt[:start], "\n\n"), prompt[start+len(block):])
		}
		from = start + 1
	}
}

// joinAround joins what stood before and after a removed block; with
// nothing before, the blank line that led into after goes too.
func joinAround(before, after string) string {
	if before == "" {
		after = strings.TrimPrefix(after, "\n\n")
	}
	return before + after
}

// MergeSystemPrompt combines Leo's built-in nudge with any user-configured
// prompt into a single value, nudge first. Returns "" when there is nothing
// to append. Kept for callers that render a single merged string rather than
// threading LaunchSpec.SystemContext through an adapter.
func MergeSystemPrompt(cfg *config.Config, userPrompt string) string {
	builtin := LeoNudge(cfg, "")
	switch {
	case builtin == "":
		return userPrompt
	case userPrompt == "":
		return builtin
	default:
		return builtin + "\n\n" + userPrompt
	}
}

// mcpConfig is the Claude Code MCP config shape wiring the leo server.
// Structs (not maps) keep the key order stable: command before args.
type mcpConfig struct {
	MCPServers map[string]mcpServer `json:"mcpServers"`
}

type mcpServer struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

func (s Server) mcpConfig() mcpConfig {
	return mcpConfig{MCPServers: map[string]mcpServer{
		"leo": {Command: s.Executable(), Args: s.Args()},
	}}
}

func (s Server) buildConfig() []byte {
	out, err := json.MarshalIndent(s.mcpConfig(), "", "  ")
	if err != nil {
		// Strings and string slices always marshal; unreachable.
		panic(fmt.Sprintf("leomcp: marshal MCP config: %v", err))
	}
	return append(out, '\n')
}

// InlineConfig returns the Leo bridge as compact JSON for strict Claude MCP
// profiles. Unlike EnsureConfig it never touches the filesystem.
func (s Server) InlineConfig() string {
	out, err := json.Marshal(s.mcpConfig())
	if err != nil {
		panic(fmt.Sprintf("leomcp: marshal MCP config: %v", err))
	}
	return string(out)
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
