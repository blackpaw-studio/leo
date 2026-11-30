package pi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"
)

const (
	mcpFileName = "mcp.json"
	// sessionFileName is where leo's extension records the session id of an
	// interactive launch (see EnvSessionFile).
	sessionFileName = "leo-session-id"
	leoServerName   = "leo"
)

// overlayOwned are the overlay entries leo writes itself; never linked.
var overlayOwned = []string{mcpFileName, sessionFileName}

// LeoMCPBridge describes leo's MCP server entry in the overlay mcp.json. It
// carries no environment: pi's stdio servers inherit pi's whole process env
// (verified on pi 1.7.0), so the server finds its identity and token where
// every launch path already puts them, and nothing secret reaches disk.
// ToolTimeout raises pi's per-request deadline (60 s by default), which would
// otherwise cut off long-running tools like leo_consult.
type LeoMCPBridge struct {
	Command     []string
	ToolTimeout time.Duration
}

// userAgentDir is the pi agent dir a launch would use on its own, resolved
// as pi does from the launch's env over the daemon's: PI_CODING_AGENT_DIR,
// else $HOME/.pi/agent. env is LaunchSpec.Env, so a template, task or named
// environment that points pi at another account is honoured.
func userAgentDir(env map[string]string) (string, error) {
	lookup := func(key string) string {
		if v, ok := env[key]; ok {
			return v
		}
		return os.Getenv(key)
	}
	if dir := lookup("PI_CODING_AGENT_DIR"); dir != "" {
		return filepath.Clean(dir), nil
	}
	home := lookup("HOME")
	if home == "" {
		var err error
		if home, err = os.UserHomeDir(); err != nil {
			return "", err
		}
	}
	return filepath.Join(home, ".pi", "agent"), nil
}

// ensureOverlay builds the overlay agent dir: every entry of the user's agent
// dir linked in, except mcp.json, which is generated (the user's servers plus
// leo's; leo's alone for a read-only launch). The user's files are never
// written. Idempotent: an unchanged mcp.json is not rewritten.
func ensureOverlay(dir, user string, bridge *LeoMCPBridge, readOnly bool) error {
	// Sessions must land in the user's dir (pi --resume finds them there),
	// so the link needs a target even before the user's first pi run.
	if err := os.MkdirAll(filepath.Join(user, "sessions"), 0o700); err != nil {
		return fmt.Errorf("pi: creating %s: %w", filepath.Join(user, "sessions"), err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("pi: creating overlay %s: %w", dir, err)
	}
	// #nosec G302 -- a directory needs the owner execute bit; 0700 is owner-only
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("pi: overlay %s: %w", dir, err)
	}
	if err := syncLinks(dir, user); err != nil {
		return err
	}
	content, err := overlayMCP(filepath.Join(user, mcpFileName), bridge, readOnly)
	if err != nil {
		return err
	}
	return writeIfChanged(filepath.Join(dir, mcpFileName), content)
}

// syncLinks links each user entry into dir and drops links whose target is
// gone. Entries pi created in the overlay itself (real files) are left alone.
func syncLinks(dir, user string) error {
	entries, err := os.ReadDir(user)
	if err != nil {
		return fmt.Errorf("pi: reading %s: %w", user, err)
	}
	want := map[string]bool{}
	for _, e := range entries {
		if slices.Contains(overlayOwned, e.Name()) {
			continue
		}
		want[e.Name()] = true
		if err := ensureLink(filepath.Join(dir, e.Name()), filepath.Join(user, e.Name())); err != nil {
			return err
		}
	}
	existing, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("pi: reading overlay %s: %w", dir, err)
	}
	for _, e := range existing {
		if want[e.Name()] || e.Type()&os.ModeSymlink == 0 {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
			return fmt.Errorf("pi: pruning overlay link: %w", err)
		}
	}
	return nil
}

// ensureLink points link at target, replacing a link that points elsewhere.
// A real file or dir at link (pi wrote it into the overlay) is kept.
func ensureLink(link, target string) error {
	current, err := os.Readlink(link)
	switch {
	case err == nil && current == target:
		return nil
	case err == nil:
		if err := os.Remove(link); err != nil {
			return fmt.Errorf("pi: replacing overlay link: %w", err)
		}
	case !os.IsNotExist(err):
		if _, statErr := os.Lstat(link); statErr == nil {
			return nil // not a symlink: pi's own file in the overlay
		}
	}
	if err := os.Symlink(target, link); err != nil {
		return fmt.Errorf("pi: linking %s: %w", target, err)
	}
	return nil
}

// overlayMCP renders the overlay mcp.json from the user's file at path
// (absent = no servers). Top-level settings beside mcpServers are kept,
// except on a read-only launch, which gets leo's server alone.
func overlayMCP(path string, bridge *LeoMCPBridge, readOnly bool) ([]byte, error) {
	doc := map[string]json.RawMessage{}
	servers := map[string]json.RawMessage{}
	if !readOnly {
		var err error
		if doc, servers, err = readUserMCP(path); err != nil {
			return nil, err
		}
	}
	if bridge != nil && len(bridge.Command) > 0 {
		entry, err := json.Marshal(leoServer(bridge))
		if err != nil {
			return nil, fmt.Errorf("pi: rendering leo's MCP entry: %w", err)
		}
		servers[leoServerName] = entry
	}
	rawServers, err := json.Marshal(servers)
	if err != nil {
		return nil, fmt.Errorf("pi: rendering mcp.json: %w", err)
	}
	doc["mcpServers"] = rawServers
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("pi: rendering mcp.json: %w", err)
	}
	return append(out, '\n'), nil
}

func readUserMCP(path string) (map[string]json.RawMessage, map[string]json.RawMessage, error) {
	doc := map[string]json.RawMessage{}
	servers := map[string]json.RawMessage{}
	b, err := os.ReadFile(path) // #nosec G304 -- the user's pi mcp.json
	if os.IsNotExist(err) {
		return doc, servers, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("pi: reading %s: %w", path, err)
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, nil, fmt.Errorf("pi: %s is not valid JSON: %w", path, err)
	}
	if raw, ok := doc["mcpServers"]; ok && string(raw) != "null" {
		if err := json.Unmarshal(raw, &servers); err != nil {
			return nil, nil, fmt.Errorf("pi: %s: mcpServers is not an object: %w", path, err)
		}
	}
	return doc, servers, nil
}

type leoServerEntry struct {
	Command  string   `json:"command"`
	Args     []string `json:"args"`
	Exposure string   `json:"exposure"`
	Timeout  int64    `json:"timeout,omitempty"`
}

// leoServer is leo's entry. Exposure is direct: pi's default (codemode)
// hides MCP tools from the model unless it writes a script to reach them.
func leoServer(b *LeoMCPBridge) leoServerEntry {
	args := append([]string{}, b.Command[1:]...)
	return leoServerEntry{Command: b.Command[0], Args: args, Exposure: "direct", Timeout: int64(b.ToolTimeout / time.Second)}
}

// writeIfChanged writes content to path (0600) via a temp file and rename,
// unless path already holds exactly content.
func writeIfChanged(path string, content []byte) error {
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, content) { // #nosec G304 -- leo-owned overlay path
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".leo-*")
	if err != nil {
		return fmt.Errorf("pi: writing %s: %w", path, err)
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("pi: writing %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("pi: writing %s: %w", path, err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("pi: installing %s: %w", path, err)
	}
	return nil
}

// ensureExtension writes leo's extension to its content-addressed path.
func ensureExtension() (string, error) {
	path, err := extensionPath()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("pi: creating extension dir: %w", err)
	}
	return path, writeIfChanged(path, extensionSource)
}
