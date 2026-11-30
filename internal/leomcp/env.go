package leomcp

import (
	"encoding/json"
	"log"
	"slices"
	"strconv"
	"strings"

	"github.com/blackpaw-studio/leo/internal/config"
	codexharness "github.com/blackpaw-studio/leo/internal/harness/codex"
	opencodeharness "github.com/blackpaw-studio/leo/internal/harness/opencode"
	piharness "github.com/blackpaw-studio/leo/internal/harness/pi"
)

// Environment variables `leo mcp-server` (internal/mcp) reads to bind itself
// to a process and authenticate against the daemon. Without EnvWebPort and
// EnvAPIToken the server degrades to local-only mode (leo_skill only).
const (
	EnvProcessName = "LEO_PROCESS_NAME"
	EnvWebPort     = "LEO_WEB_PORT"
	EnvAPIToken    = "LEO_API_TOKEN" // #nosec G101 -- the variable name, not a credential
	EnvDispatchID  = "LEO_DISPATCH_ID"
	EnvPermissions = "LEO_PERMISSIONS"
	// EnvAttentionToken is the launch's attention token, which leo_progress
	// reports under. Only a hook-launched supervised agent has one.
	EnvAttentionToken = "LEO_ATTENTION_TOKEN" // #nosec G101 -- the variable name, not a credential
	// EnvBrief is "1" when the launch started with agent briefs on
	// (brief.enabled): the server then lists leo_brief from the start.
	EnvBrief = "LEO_BRIEF"
)

// ReservedEnv are the variables `leo mcp-server` trusts for identity and
// credentials. Leo alone sets them for a dispatch child: whatever the daemon's
// environment, a template's env, or tmux's global environment carries for them
// must not reach a child (see WithoutReserved).
var ReservedEnv = []string{EnvAPIToken, EnvWebPort, EnvProcessName, EnvPermissions, EnvDispatchID, EnvAttentionToken, EnvBrief}

// WithoutReserved returns a copy of the KEY=VALUE entries without any
// reserved variable.
func WithoutReserved(entries []string) []string {
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		key, _, _ := strings.Cut(entry, "=")
		if !slices.Contains(ReservedEnv, key) {
			out = append(out, entry)
		}
	}
	return out
}

// WithoutReservedMap returns a copy of env without any reserved variable.
func WithoutReservedMap(env map[string]string) map[string]string {
	out := make(map[string]string, len(env))
	for k, v := range env {
		if !slices.Contains(ReservedEnv, k) {
			out[k] = v
		}
	}
	return out
}

// DispatchProcessPrefix prefixes the LEO_PROCESS_NAME of a dispatch child.
// The name deliberately matches no supervised agent, so tools keyed on it
// (leo_clear, leo_interrupt, leo_send_message's sender) can never act on, or
// speak as, the root agent that started the dispatch. Attribution of nested
// dispatches rides EnvDispatchID instead (the daemon resolves the root caller
// from the parent dispatch record).
const DispatchProcessPrefix = "dispatch:"

// BridgeEnvNames returns the env-var *names* a codex bridge forwards into the
// leo MCP server (codex forwards by name, so a variable missing here never
// reaches the server). EnvAttentionToken is named for leo_progress. EnvDispatchID is always named: codex skips a named
// variable that is unset, so supervised agents are unaffected, and a codex run
// inside a dispatch needs it for the dispatch-scoped tool restrictions.
func BridgeEnvNames(restricted bool) []string {
	names := []string{EnvProcessName, EnvWebPort, EnvAPIToken, EnvDispatchID, EnvAttentionToken, EnvBrief}
	if restricted {
		names = append(names, EnvPermissions)
	}
	return names
}

// PermissionsEnv renders tmpl's permissions as the single-entry env overlay
// the leo MCP server reads at startup, or nil when the template places no
// restriction.
func PermissionsEnv(tmpl config.TemplateConfig) map[string]string {
	if tmpl.Permissions.IsZero() {
		return nil
	}
	payload, err := json.Marshal(tmpl.Permissions)
	if err != nil {
		// Unreachable for a struct of string slices, but failing open would
		// silently hand the agent the full tool surface. Drop the overlay and
		// say so; the MCP server then runs unrestricted, which the log makes
		// visible rather than silent.
		log.Printf("[leomcp] marshaling permissions: %v", err)
		return nil
	}
	return map[string]string{EnvPermissions: string(payload)}
}

// DispatchChildEnv is the leo MCP environment of a leo_dispatch subagent with
// the given dispatch id: its own attributable process name, the dispatch id
// (which scopes the server's dispatch-only restrictions and parents nested
// dispatches), the template's permissions, and — when the daemon's web
// listener is enabled — the port. It deliberately omits EnvAPIToken: the
// server only runs in full mode once the caller also supplies the token, and
// the token is a secret each launch path must deliver through process
// environment or a file, never argv (see the interactive runtime).
func DispatchChildEnv(cfg *config.Config, tmpl config.TemplateConfig, id string) map[string]string {
	env := map[string]string{
		EnvProcessName: DispatchProcessPrefix + id,
		EnvDispatchID:  id,
	}
	for k, v := range PermissionsEnv(tmpl) {
		env[k] = v
	}
	if cfg != nil && cfg.Web.Enabled {
		env[EnvWebPort] = strconv.Itoa(cfg.WebPort())
	}
	return env
}

// CodexBridge is the codex harness's leo MCP bridge: the server command plus
// the by-name env whitelist (values stay out of ps-visible argv).
func (s Server) CodexBridge(restricted bool) *codexharness.LeoMCPBridge {
	return &codexharness.LeoMCPBridge{
		Command:      s.Executable(),
		Args:         s.Args(),
		EnvVars:      BridgeEnvNames(restricted),
		ApprovalMode: "approve",
		ToolTimeout:  ToolTimeout,
	}
}

// OpencodeBridge is the opencode harness's leo MCP bridge. opencode carries
// the server's environment inside its per-spawn config, so env travels as part
// of the launch env overlay, never argv.
func (s Server) OpencodeBridge(env map[string]string) *opencodeharness.LeoMCPBridge {
	return &opencodeharness.LeoMCPBridge{Command: s.Command(), Env: env, ToolTimeout: ToolTimeout}
}

// PiBridge is the pi harness's leo MCP bridge: the server command only. pi's
// stdio servers inherit pi's process env, so identity and token reach the
// server from the launch env and never land in the overlay mcp.json.
func (s Server) PiBridge() *piharness.LeoMCPBridge {
	return &piharness.LeoMCPBridge{Command: s.Command(), ToolTimeout: ToolTimeout}
}
