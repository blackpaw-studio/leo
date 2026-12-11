package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A bad appearance rule is a `leo validate` warning: loadConfig (behind
// validate, `leo service start` and `leo run`) still succeeds, and a
// warning-only result exits 0.
func TestValidateWarnsOnBadAppearanceRule(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "leo.yaml")
	yaml := "appearance_rules:\n  - when: {field: name, op: is, value: x}\n    color: magenta\n"
	if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	oldCfgFile := cfgFile
	cfgFile = cfgPath
	t.Cleanup(func() { cfgFile = oldCfgFile })

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig() = %v, want a bad appearance rule not to block it", err)
	}
	findings := configWarningFindings(cfg)
	var got *Finding
	for i := range findings {
		if findings[i].Check == "appearance" {
			got = &findings[i]
		}
	}
	if got == nil || got.Severity != SeverityWarn || !strings.HasPrefix(got.Message, `appearance_rules[0]: color "magenta"`) {
		t.Fatalf("findings = %+v, want an appearance warning for rule 0", findings)
	}
	var emitErr error
	captureStdoutForConfigTests(t, func() { emitErr = emitValidateText(findings, cfg) })
	if emitErr != nil {
		t.Fatalf("leo validate with only the appearance warning = %v, want exit 0", emitErr)
	}
}

func TestValidateWarnsOnOverlongAppearanceSection(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "leo.yaml")
	yaml := "appearance_rules:\n  - when: {field: name, op: is, value: x}\n    section: " + strings.Repeat("s", 41) + "\n"
	if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	oldCfgFile := cfgFile
	cfgFile = cfgPath
	t.Cleanup(func() { cfgFile = oldCfgFile })

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig() = %v", err)
	}
	for _, f := range configWarningFindings(cfg) {
		if f.Check == "appearance" && strings.HasPrefix(f.Message, "appearance_rules[0]: section must be at most 40 characters") {
			return
		}
	}
	t.Fatalf("no over-long section warning in %+v", configWarningFindings(cfg))
}

// A persistent task's fields that an `owner:` target ignores surface as
// `leo validate` warnings, not errors.
func TestValidateWarnsOnIgnoredOwnerTargetFields(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "leo.yaml")
	yaml := "tasks:\n  promo:\n    schedule: \"0 7 * * *\"\n    prompt_file: p.md\n    enabled: true\n    runtime: persistent\n    owner: marketing\n    model: opus\n"
	if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	oldCfgFile := cfgFile
	cfgFile = cfgPath
	t.Cleanup(func() { cfgFile = oldCfgFile })

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig() = %v, want an ignored field not to block it", err)
	}
	var got *Finding
	for _, f := range configWarningFindings(cfg) {
		if f.Check == "task-owner" {
			f := f
			got = &f
		}
	}
	if got == nil || got.Severity != SeverityWarn || !strings.Contains(got.Message, "tasks.promo.model is ignored for targeting") {
		t.Fatalf("findings = %+v, want a task-owner warning", configWarningFindings(cfg))
	}
}
