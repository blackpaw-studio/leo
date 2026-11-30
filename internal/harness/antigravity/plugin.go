package antigravity

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/blackpaw-studio/leo/internal/harness"
)

// The leo agy plugin. agy loads hooks and MCP servers only from global
// config or plugins (workspace hooks need a git repo), so leo installs one
// plugin into the user's agy config and keeps it current. It is inert
// outside leo-launched sessions: the hook command prints a pass-through
// reply and the MCP server serves no tools without leo's env.

const pluginName = "leo"

// pluginFiles are the files leo generates, in a stable order.
var pluginFiles = []string{"plugin.json", "hooks.json", "mcp_config.json"}

// allToolsMatcher sends every tool call through the PreToolUse hook, so a
// read-only launch can deny by default (tools agy adds later included).
// Outside a read-only launch the hook answers "ask", agy's normal flow.
const allToolsMatcher = ".*"

// installTimeout bounds `agy plugin install`: a quarantined agy cask hangs
// silently in _dyld_start, which must not wedge a launch.
const installTimeout = 60 * time.Second

// runAgyFn runs agy with the launch env overlaid on the daemon's. Tests
// replace it.
var runAgyFn = func(env map[string]string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), installTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "agy", args...) // #nosec G204 -- fixed binary, leo-built args
	cmd.Env = overlayEnv(os.Environ(), env)
	cmd.WaitDelay = 5 * time.Second
	return cmd.CombinedOutput()
}

// overlayEnv returns base with every key in over set to its value.
func overlayEnv(base []string, over map[string]string) []string {
	out := make([]string, 0, len(base)+len(over))
	for _, kv := range base {
		if k, _, ok := cutEnv(kv); ok {
			if _, replaced := over[k]; replaced {
				continue
			}
		}
		out = append(out, kv)
	}
	keys := make([]string, 0, len(over))
	for k := range over {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, k+"="+over[k])
	}
	return out
}

func cutEnv(kv string) (string, string, bool) {
	for i := 0; i < len(kv); i++ {
		if kv[i] == '=' {
			return kv[:i], kv[i+1:], true
		}
	}
	return "", "", false
}

var pluginMu sync.Mutex

// geminiDir is agy's config root for a launch env: $HOME/.gemini, with HOME
// taken from the launch env first.
func geminiDir(env map[string]string) string {
	home := env["HOME"]
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	return filepath.Join(home, ".gemini")
}

// leoStateDir holds leo's own agy-side state (staged plugin, content hash,
// conversation-id files), outside agy's config tree.
func leoStateDir(env map[string]string) string { return filepath.Join(geminiDir(env), "leo") }

// TurnHooks adds nothing to an interactive dispatch's argv: the leo plugin
// (PrepareInteractive) already reports every turn while LEO_DISPATCH_ID is
// set in agy's environment.
func (Antigravity) TurnHooks([]string) ([]string, error) { return nil, nil }

// PrepareHeadless installs or refreshes the leo agy plugin before a
// scheduled task or headless dispatch.
func (Antigravity) PrepareHeadless(env map[string]string, leoBin string) error {
	return EnsurePlugin(env, leoBin)
}

// PrepareInteractive installs or refreshes the leo agy plugin before an
// interactive dispatch launch.
func (Antigravity) PrepareInteractive(env map[string]string, _, leoBin string) error {
	return EnsurePlugin(env, leoBin)
}

// EnsurePlugin stages the leo plugin generated for leoBin and installs it with
// `agy plugin install` when its content changed or the installed files differ
// from leo's. Installs are serialized; the hash is recorded only after a
// verified install, so a failure retries on the next launch. Every call then
// confirms agy lists the plugin as enabled: a disablement survives reinstalls,
// and agy without leo's hooks would run unguarded and never report its turns.
// A reinstall reaches running agy sessions only when they relaunch.
func EnsurePlugin(env map[string]string, leoBin string) error {
	files, err := pluginContents(leoBin)
	if err != nil {
		return err
	}
	sum := contentHash(files)
	state := leoStateDir(env)
	staged := filepath.Join(state, "plugin", pluginName)
	hashPath := filepath.Join(state, "plugin.sha256")
	installed := filepath.Join(geminiDir(env), "config", "plugins", pluginName)

	pluginMu.Lock()
	defer pluginMu.Unlock()
	prev, err := os.ReadFile(hashPath) // #nosec G304 -- leo-owned path
	if err != nil || string(prev) != sum || installedMismatch(installed, files) != "" {
		if err := install(env, staged, installed, files); err != nil {
			return err
		}
		if err := os.WriteFile(hashPath, []byte(sum), 0o600); err != nil {
			return fmt.Errorf("antigravity: recording plugin hash: %w", err)
		}
	}
	return checkEnabled(env)
}

// install stages files and installs them, then checks agy installed exactly
// those files.
func install(env map[string]string, staged, installed string, files map[string][]byte) error {
	if err := writeStaged(staged, files); err != nil {
		return err
	}
	if out, err := runAgyFn(env, "plugin", "install", staged); err != nil {
		return fmt.Errorf("antigravity: agy plugin install %s: %w: %s", staged, err, bytes.TrimSpace(out))
	}
	if name := installedMismatch(installed, files); name != "" {
		return fmt.Errorf("antigravity: after agy plugin install, %s does not match the file leo generated; leo will not launch agy without its own hooks (remove %s and retry)", filepath.Join(installed, name), installed)
	}
	return nil
}

// installedMismatch names the first plugin file whose installed copy is
// missing or differs from files, or returns "".
func installedMismatch(dir string, files map[string][]byte) string {
	for _, name := range pluginFiles {
		b, err := os.ReadFile(filepath.Join(dir, name)) // #nosec G304 -- agy's plugin dir under the launch HOME
		if err != nil || !bytes.Equal(b, files[name]) {
			return name
		}
	}
	return ""
}

// checkEnabled fails unless `agy plugin list --json` shows the leo plugin
// enabled.
func checkEnabled(env map[string]string) error {
	out, err := runAgyFn(env, "plugin", "list", "--json")
	if err != nil {
		return fmt.Errorf("antigravity: agy plugin list: %w: %s", err, bytes.TrimSpace(out))
	}
	var plugins []struct {
		Name    string `json:"name"`
		Enabled bool   `json:"enabled"`
	}
	if err := json.Unmarshal(out, &plugins); err != nil {
		return fmt.Errorf("antigravity: reading agy plugin list --json: %w", err)
	}
	for _, p := range plugins {
		if p.Name != pluginName {
			continue
		}
		if !p.Enabled {
			return fmt.Errorf("antigravity: the leo agy plugin is disabled under %s, so agy would run without leo's hooks; run `agy plugin enable leo` (with HOME=%s) and retry", geminiDir(env), filepath.Dir(geminiDir(env)))
		}
		return nil
	}
	return fmt.Errorf("antigravity: agy does not list the leo plugin after installing it into %s; leo will not launch agy without its hooks", geminiDir(env))
}

func writeStaged(dir string, files map[string][]byte) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("antigravity: staging plugin: %w", err)
	}
	for _, name := range pluginFiles {
		if err := os.WriteFile(filepath.Join(dir, name), files[name], 0o600); err != nil {
			return fmt.Errorf("antigravity: staging %s: %w", name, err)
		}
	}
	return nil
}

func contentHash(files map[string][]byte) string {
	h := sha256.New()
	for _, name := range pluginFiles {
		fmt.Fprintf(h, "%s\x00%d\x00", name, len(files[name]))
		h.Write(files[name])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// pluginContents renders the plugin's files for leoBin ("" = leo on PATH).
func pluginContents(leoBin string) (map[string][]byte, error) {
	if leoBin == "" {
		leoBin = "leo"
	}
	type handler struct {
		Type    string `json:"type"`
		Command string `json:"command"`
	}
	type group struct {
		Matcher string    `json:"matcher"`
		Hooks   []handler `json:"hooks"`
	}
	hook := func(event string) handler {
		return handler{Type: "command", Command: harness.ShellCommand([]string{leoBin, "hook", "antigravity", event})}
	}
	// Struct fields keep the event order stable in the generated file.
	hooks := map[string]any{pluginName: struct {
		SessionStart  []handler `json:"SessionStart"`
		PreInvocation []handler `json:"PreInvocation"`
		Stop          []handler `json:"Stop"`
		PreToolUse    []group   `json:"PreToolUse"`
	}{
		SessionStart:  []handler{hook(eventSessionStart)},
		PreInvocation: []handler{hook(eventPreInvocation)},
		Stop:          []handler{hook(eventStop)},
		PreToolUse:    []group{{Matcher: allToolsMatcher, Hooks: []handler{hook(eventPreToolUse)}}},
	}}
	manifest := struct {
		Name        string `json:"name"`
		Version     string `json:"version"`
		Description string `json:"description"`
	}{pluginName, "1.0.0", "Leo agent supervisor integration: turn hooks and the leo MCP server. Inert outside leo-launched sessions."}
	mcp := map[string]any{"mcpServers": map[string]any{"leo": struct {
		Command string   `json:"command"`
		Args    []string `json:"args"`
	}{leoBin, []string{"mcp-server"}}}}

	files := map[string][]byte{}
	for name, v := range map[string]any{"plugin.json": manifest, "hooks.json": hooks, "mcp_config.json": mcp} {
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("antigravity: rendering %s: %w", name, err)
		}
		files[name] = append(b, '\n')
	}
	return files, nil
}

// agy hook event names leo subscribes to.
const (
	eventSessionStart  = "SessionStart"
	eventPreInvocation = "PreInvocation"
	eventStop          = "Stop"
	eventPreToolUse    = "PreToolUse"
)
