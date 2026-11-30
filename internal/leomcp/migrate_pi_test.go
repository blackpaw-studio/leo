package leomcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/harness"
	piharness "github.com/blackpaw-studio/leo/internal/harness/pi"
)

// piLaunch renders a real pi agent launch whose overlay mcp.json runs leo's
// MCP server as a bare "leo", the shape a record persisted before the daemon
// pointed it at its own binary.
func piLaunch(t *testing.T) ([]string, map[string]string, string) {
	t.Helper()
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	spec := harness.LaunchSpec{Kind: harness.KindAgent, Name: "migrate-me", Options: piharness.Options{
		LeoMCP: &piharness.LeoMCPBridge{Command: []string{"leo", "mcp-server"}, ToolTimeout: time.Minute},
	}}
	args, err := piharness.Pi{}.Args(spec)
	if err != nil {
		t.Fatal(err)
	}
	env, err := piharness.Pi{}.Env(spec)
	if err != nil {
		t.Fatal(err)
	}
	dir := ""
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--agent-dir" {
			dir = args[i+1]
		}
	}
	return args, env, filepath.Join(dir, "mcp.json")
}

func leoEntry(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		MCPServers map[string]map[string]any `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.MCPServers["leo"]
}

func TestMigrateLaunchPiRewritesTheOverlayLeoCommand(t *testing.T) {
	args, env, mcpPath := piLaunch(t)
	gotArgs, gotEnv, err := Server{Bin: migrateBin}.MigrateLaunch(&config.Config{}, "pi", args, env)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotArgs, args) || !reflect.DeepEqual(gotEnv, env) {
		t.Errorf("argv/env changed: %q %v", gotArgs, gotEnv)
	}
	leo := leoEntry(t, mcpPath)
	if leo["command"] != migrateBin || !reflect.DeepEqual(leo["args"], []any{"mcp-server"}) || leo["exposure"] != "direct" {
		t.Fatalf("leo entry = %v, want the command migrated and the rest kept", leo)
	}
	if info, err := os.Stat(mcpPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("overlay mcp.json mode = %v (%v), want 0600 kept", info.Mode().Perm(), err)
	}
}

func TestMigrateLaunchPiLeavesAnAgentDirOutsideLeosOverlaysAlone(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.json")
	original := `{"mcpServers":{"leo":{"command":"leo","args":["mcp-server"]}}}`
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := (Server{Bin: migrateBin}).MigrateLaunch(&config.Config{}, "pi", []string{"--agent-dir", dir}, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != original {
		t.Fatalf("a user's agent dir was rewritten: %s", got)
	}
}
