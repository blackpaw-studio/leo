package config

import (
	"slices"
	"testing"
)

func renameFixture() *Config {
	cfg := partialProfileFixture()
	cfg.Templates["rocket"] = TemplateConfig{DelegationProfile: "partial"}
	cfg.Templates["booster"] = TemplateConfig{DelegationProfile: "partial"}
	cfg.Templates["other"] = TemplateConfig{DelegationProfile: "secondary"}
	return cfg
}

func TestRenameProfileRewritesTemplateReferencesAndActive(t *testing.T) {
	cfg := renameFixture()
	next, err := RenameProfile(cfg, "partial", "fresh")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := next.Delegation.Profiles["fresh"]; !ok || hasProfile(next.Delegation.Profiles, "partial") {
		t.Fatalf("profiles = %v", next.Delegation.Profiles)
	}
	for name, want := range map[string]string{"rocket": "fresh", "booster": "fresh", "other": "secondary", "worker-template": ""} {
		if got := next.Templates[name].DelegationProfile; got != want {
			t.Errorf("template %s profile = %q, want %q", name, got, want)
		}
	}
	if err := next.Validate(); err != nil {
		t.Fatalf("renamed config must validate: %v", err)
	}
	active, err := RenameProfile(cfg, "primary", "main")
	if err != nil || active.Delegation.ActiveProfile != "main" {
		t.Fatalf("active = %q, %v", active.Delegation.ActiveProfile, err)
	}
}

func TestRenameProfileLeavesTheOriginalUntouched(t *testing.T) {
	cfg := renameFixture()
	if _, err := RenameProfile(cfg, "partial", "fresh"); err != nil {
		t.Fatal(err)
	}
	if !hasProfile(cfg.Delegation.Profiles, "partial") || cfg.Templates["rocket"].DelegationProfile != "partial" {
		t.Fatal("RenameProfile mutated its input")
	}
}

func TestRenameProfileRejectsBadNames(t *testing.T) {
	cfg := renameFixture()
	for name, args := range map[string][2]string{
		"empty": {"partial", ""}, "same": {"partial", "partial"},
		"missing": {"ghost", "x"}, "collision": {"partial", "primary"},
	} {
		if _, err := RenameProfile(cfg, args[0], args[1]); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	if _, err := RenameProfile(&Config{}, "a", "b"); err == nil {
		t.Error("no delegation block: want an error")
	}
}

func TestTemplatesUsingProfileIsSorted(t *testing.T) {
	got := renameFixture().TemplatesUsingProfile("partial")
	if !slices.Equal(got, []string{"booster", "rocket"}) {
		t.Fatalf("got %v", got)
	}
	if got := renameFixture().TemplatesUsingProfile("nobody"); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
}
