package cli

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/leomcp"
)

// templateProfileCLIConfig adds a "review" role only the active profile maps,
// and a template "rocket" on profile b, which maps implement alone.
func templateProfileCLIConfig() *config.Config {
	cfg := delegationCLIConfig()
	cfg.Templates["rocket"] = config.TemplateConfig{DelegationProfile: "b"}
	a := cfg.Delegation.Profiles["a"]
	a.Roles = map[string]config.RoleTarget{"implement": {Template: "one"}, "review": {Template: "one"}}
	cfg.Delegation.Profiles["a"] = a
	cfg.Delegation.Roles["review"] = config.RoleSpec{UseFor: "check code"}
	return cfg
}

func useTemplateProfileConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := templateProfileCLIConfig()
	path := filepath.Join(t.TempDir(), "leo.yaml")
	if err := config.Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	old := cfgFile
	cfgFile = path
	t.Cleanup(func() { cfgFile = old })
	return cfg
}

func TestDelegationResolveUnderATemplateProfile(t *testing.T) {
	useTemplateProfileConfig(t)
	out, _, err := delegationCommand(t, "resolve", "implement", "--template", "rocket")
	if err != nil || !strings.HasPrefix(out.String(), "implement\ttwo\t") || strings.Contains(out.String(), "fallback") {
		t.Fatalf("resolve=%q err=%v", out, err)
	}
	out, _, err = delegationCommand(t, "resolve", "review", "--template", "rocket")
	if err != nil || !strings.HasPrefix(out.String(), "review\tone\t") || !strings.HasSuffix(out.String(), "\tfallback\n") {
		t.Fatalf("a role the template profile does not map must resolve through the default and say so: %q err=%v", out, err)
	}
}

func TestDelegationResolveWithoutTemplateIsUnchanged(t *testing.T) {
	useTemplateProfileConfig(t)
	out, _, err := delegationCommand(t, "resolve", "review")
	if err != nil || strings.Contains(out.String(), "fallback") || !strings.HasPrefix(out.String(), "review\tone\t") {
		t.Fatalf("resolve=%q err=%v", out, err)
	}
	out, _, err = delegationCommand(t, "resolve", "implement", "--template", "one")
	if err != nil || !strings.HasPrefix(out.String(), "implement\tone\t") || strings.Contains(out.String(), "fallback") {
		t.Fatalf("a template without a profile uses the default: %q err=%v", out, err)
	}
}

func TestDelegationShowUnderATemplateProfile(t *testing.T) {
	useTemplateProfileConfig(t)
	out, _, err := delegationCommand(t, "show", "--template", "rocket")
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	if err != nil || len(lines) != 3 || lines[0] != "b" || !strings.HasPrefix(lines[1], "implement\ttwo\t") || !strings.HasPrefix(lines[2], "review\tone\t") || !strings.HasSuffix(lines[2], "\tfallback") {
		t.Fatalf("show=%q err=%v", out, err)
	}
}

func TestDelegationRenderForATemplateProfile(t *testing.T) {
	cfg := useTemplateProfileConfig(t)
	out, _, err := delegationCommand(t, "render", "--template", "rocket")
	if err != nil || out.String() != leomcp.DelegationBlock(cfg, "b") {
		t.Fatalf("render=%q err=%v", out, err)
	}
}

func TestDelegationTemplateFlagErrors(t *testing.T) {
	useTemplateProfileConfig(t)
	for name, args := range map[string][]string{
		"unknown template":      {"resolve", "implement", "--template", "ghost"},
		"show profile and flag": {"show", "a", "--template", "rocket"},
	} {
		if _, _, err := delegationCommand(t, args...); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}
