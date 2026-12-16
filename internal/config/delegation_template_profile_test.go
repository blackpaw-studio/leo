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

func partialProfileFixture() *Config {
	cfg := delegationFixture()
	cfg.Delegation.Profiles["partial"] = Profile{Roles: map[string]RoleTarget{
		"implement": {Template: "planner-template", Effort: "low"},
	}}
	return cfg
}

func TestResolveRoleUsesNamedProfile(t *testing.T) {
	res, err := partialProfileFixture().ResolveRole("secondary", "plan")
	if err != nil {
		t.Fatal(err)
	}
	if res.Profile != "secondary" || res.Template != "worker-template" || res.Fallback {
		t.Fatalf("res = %+v", res)
	}
}

func TestResolveRoleUnmappedRoleFallsBackToActiveProfile(t *testing.T) {
	res, err := partialProfileFixture().ResolveRole("partial", "plan")
	if err != nil {
		t.Fatal(err)
	}
	if res.Template != "planner-template" || !res.Fallback || res.Profile != "partial" {
		t.Fatalf("res = %+v", res)
	}
}

func TestResolveRoleMappedRoleIsNotFallback(t *testing.T) {
	res, err := partialProfileFixture().ResolveRole("partial", "implement")
	if err != nil {
		t.Fatal(err)
	}
	if res.Template != "planner-template" || res.Effort != "low" || res.Fallback {
		t.Fatalf("res = %+v", res)
	}
}

func TestResolveRoleEmptyProfileIsActiveProfile(t *testing.T) {
	res, err := partialProfileFixture().ResolveRole("", "implement")
	if err != nil {
		t.Fatal(err)
	}
	if res.Profile != "primary" || res.Template != "worker-template" || res.Fallback {
		t.Fatalf("res = %+v", res)
	}
}

func TestResolveRoleUnknownProfileErrors(t *testing.T) {
	_, err := partialProfileFixture().ResolveRole("ghost", "plan")
	if err == nil || !strings.Contains(err.Error(), `"ghost"`) {
		t.Fatalf("err = %v", err)
	}
}

func TestResolveRoleUnmappedEverywhereErrors(t *testing.T) {
	_, err := partialProfileFixture().ResolveRole("partial", "ghost-role")
	if err == nil || !strings.Contains(err.Error(), "ghost-role") {
		t.Fatalf("err = %v", err)
	}
}

func TestResolveRoleInvalidLeadProfileFallsBackToActive(t *testing.T) {
	allowProbes(t)
	sections := `"templates":{"good":{}},"delegation":{"active_profile":"night","profiles":{"day":{"roles":{"bad role":"good"}},"night":{"roles":{"implement":"good"}}}}`
	cfg, err := loadRawFollower(t, sections, "")
	if err != nil {
		t.Fatal(err)
	}
	res, err := cfg.ResolveRole("day", "implement")
	if err != nil || res.Template != "good" {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
}
