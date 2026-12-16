package leomcp

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/harness"
	claudeharness "github.com/blackpaw-studio/leo/internal/harness/claude"
	"github.com/blackpaw-studio/leo/internal/managed"
)

func TestEnsureConfigWritesFile(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{HomePath: dir}

	path, err := Server{}.EnsureConfig(cfg)
	if err != nil {
		t.Fatalf("EnsureConfig: %v", err)
	}
	if !strings.HasSuffix(path, "/state/leo-mcp.json") {
		t.Errorf("path = %q, want suffix /state/leo-mcp.json", path)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	var parsed struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("decode: %v", err)
	}
	leo, ok := parsed.MCPServers["leo"]
	if !ok {
		t.Fatalf("missing leo entry in %s", raw)
	}
	if leo.Command != "leo" || len(leo.Args) != 1 || leo.Args[0] != "mcp-server" {
		t.Errorf("unexpected leo entry: %+v", leo)
	}
}

func TestEnsureConfigIdempotent(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{HomePath: dir}

	path, err := Server{}.EnsureConfig(cfg)
	if err != nil {
		t.Fatalf("first EnsureConfig: %v", err)
	}
	stat1, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}

	if _, err := (Server{}).EnsureConfig(cfg); err != nil {
		t.Fatalf("second EnsureConfig: %v", err)
	}
	stat2, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if !stat1.ModTime().Equal(stat2.ModTime()) {
		t.Errorf("file rewritten on second call (mtime changed: %v -> %v)", stat1.ModTime(), stat2.ModTime())
	}
}

func TestAppendArgIncludedWhenWebDisabled(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{HomePath: dir}
	cfg.Web.Enabled = false

	args := Server{}.AppendArg([]string{"--model", "sonnet"}, cfg)
	found := false
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "--mcp-config" && strings.HasSuffix(args[i+1], "leo-mcp.json") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected --mcp-config <leo-mcp.json> in args even when web is disabled; got %v", args)
	}

	// The MCP server is always wired in now (it self-selects local-only
	// mode from its env), so the file should be written.
	if _, err := os.Stat(ConfigPath(cfg)); err != nil {
		t.Errorf("leo MCP file should exist even when web is disabled: %v", err)
	}
}

func TestAppendArgIncludedWhenWebEnabled(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{HomePath: dir}
	cfg.Web.Enabled = true

	args := Server{}.AppendArg([]string{"--model", "sonnet"}, cfg)
	found := false
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "--mcp-config" && strings.HasSuffix(args[i+1], "leo-mcp.json") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected --mcp-config <leo-mcp.json> in args; got %v", args)
	}
}

func TestAppendArgSkippedWhenHomePathEmpty(t *testing.T) {
	cfg := &config.Config{}
	cfg.Web.Enabled = true

	args := Server{}.AppendArg([]string{"--model", "sonnet"}, cfg)
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "--mcp-config" {
			t.Fatalf("expected no --mcp-config when HomePath is empty; got %v", args)
		}
	}
	if len(args) != 2 {
		t.Errorf("expected args unchanged when HomePath is empty; got %v", args)
	}
}

func TestMergeSystemPrompt(t *testing.T) {
	enabled := &config.Config{Web: config.WebConfig{Enabled: true}}
	disabled := &config.Config{Web: config.WebConfig{Enabled: false}}

	tests := []struct {
		name      string
		cfg       *config.Config
		user      string
		wantHas   []string // substrings that must appear
		wantEmpty bool
	}{
		{"disabled+no user", disabled, "", []string{"leo_skill"}, false},
		{"disabled keeps user only", disabled, "be terse", []string{"be terse", "leo_skill"}, false},
		{"enabled adds awareness", enabled, "", []string{"leo_send_message"}, false},
		{"enabled merges both", enabled, "be terse", []string{"leo_send_message", "be terse"}, false},
		{"nil cfg keeps user", nil, "be terse", []string{"be terse"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := MergeSystemPrompt(tt.cfg, tt.user)
			if tt.wantEmpty && got != "" {
				t.Fatalf("want empty, got %q", got)
			}
			for _, sub := range tt.wantHas {
				if !strings.Contains(got, sub) {
					t.Errorf("result missing %q; got %q", sub, got)
				}
			}
			// When enabled, the awareness text precedes the user text.
			if tt.cfg != nil && tt.cfg.Web.Enabled && tt.user != "" {
				if strings.Index(got, "leo_send_message") > strings.Index(got, tt.user) {
					t.Errorf("awareness text should come before user text; got %q", got)
				}
			}
		})
	}
}

func TestLeoNudge(t *testing.T) {
	enabled := &config.Config{Web: config.WebConfig{Enabled: true}}
	disabled := &config.Config{Web: config.WebConfig{Enabled: false}}

	tests := []struct {
		name      string
		cfg       *config.Config
		wantEmpty bool
		wantHas   []string
	}{
		{"nil cfg", nil, true, nil},
		{"web disabled", disabled, false, []string{"leo_skill"}},
		{"web enabled", enabled, false, []string{"leo_send_message", "leo_consult", "leo_skill"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := LeoNudge(tt.cfg, "")
			if tt.wantEmpty && got != "" {
				t.Fatalf("want empty, got %q", got)
			}
			if !tt.wantEmpty && got == "" {
				t.Fatalf("want non-empty nudge, got empty")
			}
			for _, sub := range tt.wantHas {
				if !strings.Contains(got, sub) {
					t.Errorf("result missing %q; got %q", sub, got)
				}
			}
			if tt.name == "web disabled" {
				for _, sub := range []string{"leo_send_message", "leo_consult"} {
					if strings.Contains(got, sub) {
						t.Errorf("web-disabled nudge should not mention %s; got %q", sub, got)
					}
				}
			}
		})
	}
}

func TestDelegationBlockAndNudgeGate(t *testing.T) {
	cfg := &config.Config{Web: config.WebConfig{Enabled: true}, Delegation: &config.DelegationConfig{
		Roles:         map[string]config.RoleSpec{"implement": {UseFor: "Write \"safe\" code with `tests`"}},
		ActiveProfile: "a", Profiles: map[string]config.Profile{"a": {Roles: map[string]config.RoleTarget{"implement": {Template: "hidden-template", Model: "hidden-model"}}}},
	}}
	block := DelegationBlock(cfg, "")
	if !strings.Contains(block, "implement") || !strings.Contains(block, `Write "safe" code with `+"`tests`") || strings.Contains(block, "hidden-template") || strings.Contains(block, "hidden-model") {
		t.Fatalf("block=%q", block)
	}
	if !strings.Contains(LeoNudge(cfg, ""), block) {
		t.Fatal("nudge omitted delegation block")
	}
	cfg.Web.Enabled = false
	withoutDelegation := &config.Config{Web: config.WebConfig{Enabled: false}}
	if DelegationBlock(cfg, "") != "" || LeoNudge(cfg, "") != LeoNudge(withoutDelegation, "") {
		t.Fatal("web-disabled delegation leaked")
	}
	plain := &config.Config{Web: config.WebConfig{Enabled: true}}
	if got, want := LeoNudge(plain, ""), leoMessagingNudgeText+" "+leoConsultNudgeText+" "+leoSkillNudgeText; got != want {
		t.Fatalf("absent delegation changed nudge: %q", got)
	}
}

func TestDelegationBlockMergesWithClaudeUserPrompt(t *testing.T) {
	cfg := &config.Config{Web: config.WebConfig{Enabled: true}, Delegation: &config.DelegationConfig{Roles: map[string]config.RoleSpec{"implement": {UseFor: "write code"}}, ActiveProfile: "p", Profiles: map[string]config.Profile{"p": {Roles: map[string]config.RoleTarget{"implement": {Template: "hidden"}}}}}}
	block := DelegationBlock(cfg, "")
	args, err := (claudeharness.Claude{}).Args(harness.LaunchSpec{Kind: harness.KindTask, Model: "sonnet", Workspace: "/ws", SystemContext: block, Options: claudeharness.Options{AppendSystemPrompt: "user instruction"}})
	if err != nil {
		t.Fatal(err)
	}
	for i := range args[:len(args)-1] {
		if args[i] == "--append-system-prompt" && args[i+1] == block+"\n\nuser instruction" {
			return
		}
	}
	t.Fatalf("args=%q", args)
}

// A managed install persists its stable self_path in leo-mcp.json; an
// unmanaged one keeps the running executable.
func TestEnsureConfigCommandFollowsSelfPath(t *testing.T) {
	selfPath := filepath.Join(t.TempDir(), "bin", "leo")
	if err := os.MkdirAll(filepath.Dir(selfPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(selfPath, nil, 0o755); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	running := filepath.Join(t.TempDir(), "brew-leo")
	if err := os.WriteFile(running, nil, 0o755); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	exe := func() (string, error) { return running, nil }
	tests := []struct {
		name string
		st   managed.State
		want string
	}{
		{"managed uses self_path", managed.State{Managed: true, Marker: managed.Marker{SelfPath: selfPath}}, selfPath},
		{"unmanaged uses the running executable", managed.State{}, running},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{HomePath: t.TempDir()}
			server := ResolveServer(managed.SelfExecutable(tc.st, exe), io.Discard)

			path, err := server.EnsureConfig(cfg)
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := os.ReadFile(path)
			var parsed struct {
				MCPServers map[string]struct {
					Command string `json:"command"`
				} `json:"mcpServers"`
			}
			if err := json.Unmarshal(raw, &parsed); err != nil {
				t.Fatal(err)
			}
			if got := parsed.MCPServers["leo"].Command; got != tc.want {
				t.Fatalf("command = %q, want %q", got, tc.want)
			}
		})
	}
}
