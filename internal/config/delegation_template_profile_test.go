package config

import (
	"strings"
	"testing"
)

func templateProfileFixture() *Config {
	cfg := delegationFixture()
	cfg.Templates["rocket"] = TemplateConfig{DelegationProfile: "secondary"}
	return cfg
}

func TestTemplateDelegationProfileUnknownIsValidationError(t *testing.T) {
	cfg := templateProfileFixture()
	cfg.Templates["rocket"] = TemplateConfig{DelegationProfile: "nope"}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), `templates.rocket.delegation_profile "nope" does not exist`) {
		t.Fatalf("Validate = %v", err)
	}
}

func TestTemplateDelegationProfileKnownPasses(t *testing.T) {
	cfg := templateProfileFixture()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if got := cfg.TemplateDelegationProfile("rocket"); got != "secondary" {
		t.Fatalf("TemplateDelegationProfile = %q", got)
	}
}

func TestTemplateDelegationProfileEmptyForUnsetOrUnknownTemplate(t *testing.T) {
	cfg := templateProfileFixture()
	for _, name := range []string{"worker-template", "missing", ""} {
		if got := cfg.TemplateDelegationProfile(name); got != "" {
			t.Fatalf("TemplateDelegationProfile(%q) = %q, want empty", name, got)
		}
	}
}

func TestTemplateDelegationProfileInvalidLeadFallsBackToDefault(t *testing.T) {
	allowProbes(t)
	sections := `"templates":{"good":{}},"delegation":{"active_profile":"day","profiles":{"day":{"roles":{"bad role":"good"}},"night":{"roles":{"implement":"good"}}}}`
	cfg, err := loadRawFollower(t, sections, "templates:\n  mine:\n    delegation_profile: day\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate must skip references to invalid lead profiles: %v", err)
	}
	if got := cfg.TemplateDelegationProfile("mine"); got != "" {
		t.Fatalf("TemplateDelegationProfile = %q, want default", got)
	}
}
