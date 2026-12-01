package cli

import (
	"os"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/config"
)

const cliCommentedYAML = `# hand-maintained
defaults:
  model: sonnet
  max_turns: 10
future_section: {a: 1}
templates:
  assistant: # main
    workspace: ~/agents/assistant
    remote_control: true
`

func writeCommentedConfig(t *testing.T) string {
	t.Helper()
	cfgPath := newTestTaskConfig(t, nil)
	if err := os.WriteFile(cfgPath, []byte(cliCommentedYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfgPath
}

func TestTaskAddKeepsCommentsAndUnknownKeys(t *testing.T) {
	cfgPath := writeCommentedConfig(t)
	withStubIsTTY(t, false)
	cmd := newTaskAddCmd()
	for k, v := range map[string]string{"name": "daily", "schedule": "0 9 * * *", "prompt-file": "daily.md"} {
		if err := cmd.Flags().Set(k, v); err != nil {
			t.Fatal(err)
		}
	}
	_ = withCapturedStdout(t, func() {
		if err := cmd.RunE(cmd, nil); err != nil {
			t.Fatalf("RunE: %v", err)
		}
	})

	got, _ := os.ReadFile(cfgPath)
	if !strings.HasPrefix(string(got), cliCommentedYAML) {
		t.Errorf("text outside the new task changed:\n%s", got)
	}
}

func TestSaveConfigKeepsCommentsAndUnknownKeys(t *testing.T) {
	cfgPath := writeCommentedConfig(t)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Templates["coder"] = config.TemplateConfig{Model: "opus"}
	if err := saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(cfgPath)
	if want := cliCommentedYAML + "  coder:\n    model: opus\n"; string(got) != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestSaveConfigAfterAConcurrentChangeSaysToReRun(t *testing.T) {
	cfgPath := writeCommentedConfig(t)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Templates["coder"] = config.TemplateConfig{Model: "opus"}
	const concurrent = "defaults:\n  model: haiku\n  max_turns: 3\n"
	if err := os.WriteFile(cfgPath, []byte(concurrent), 0o600); err != nil {
		t.Fatal(err)
	}

	err = saveConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "changed on disk") || !strings.Contains(err.Error(), "re-run") {
		t.Fatalf("saveConfig = %v, want a 'changed on disk … re-run' error", err)
	}
	if got, _ := os.ReadFile(cfgPath); string(got) != concurrent {
		t.Errorf("concurrent write overwritten:\n%s", got)
	}
}
