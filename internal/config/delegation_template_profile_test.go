package config

import (
	"slices"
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

func TestRenderDelegationStatusDefaultProfileIsUnchanged(t *testing.T) {
	want := "profile\trole\ttemplate\tmodel\tmodel_source\teffort\n" +
		"primary\timplement\tworker-template\trole-model\tprofile\thigh\n" +
		"primary\tplan\tplanner-template\tplanner-model\ttemplate\t\n"
	cfg := partialProfileFixture()
	for _, profile := range []string{"", "primary"} {
		if got := RenderDelegationStatus(cfg, profile); got != want {
			t.Fatalf("status(%q) =\n%q\nwant\n%q", profile, got, want)
		}
	}
}

func TestRenderDelegationStatusPartialProfileMarksFallback(t *testing.T) {
	got := RenderDelegationStatus(partialProfileFixture(), "partial")
	want := "profile\trole\ttemplate\tmodel\tmodel_source\teffort\tfallback\n" +
		"partial\timplement\tplanner-template\tplanner-model\ttemplate\tlow\tno\n" +
		"partial\tplan\tplanner-template\tplanner-model\ttemplate\t\tyes\n"
	if got != want {
		t.Fatalf("status =\n%q\nwant\n%q", got, want)
	}
}

func TestRenderDelegationStatusUnknownProfileIsEmpty(t *testing.T) {
	if got := RenderDelegationStatus(partialProfileFixture(), "ghost"); got != "" {
		t.Fatalf("status = %q", got)
	}
}

func TestRenderDelegationInstructionsListsUnionOfProfileAndActiveRoles(t *testing.T) {
	cfg := partialProfileFixture()
	cfg.Delegation.Roles = nil
	cfg.Delegation.Profiles["partial"] = Profile{Roles: map[string]RoleTarget{
		"implement": {Template: "planner-template"},
		"extra":     {Template: "worker-template"},
	}}
	got := RenderDelegationInstructions(cfg, "partial")
	for _, role := range []string{"- extra\n", "- implement\n", "- plan\n"} {
		if !strings.Contains(got, role) {
			t.Fatalf("block missing %q: %s", role, got)
		}
	}
	for _, leak := range []string{"planner-template", "worker-template"} {
		if strings.Contains(got, leak) {
			t.Fatalf("block leaked routing %q: %s", leak, got)
		}
	}
}

func TestRenderDelegationInstructionsDeclaredRolesIgnoreProfile(t *testing.T) {
	cfg := partialProfileFixture()
	if RenderDelegationInstructions(cfg, "partial") != RenderDelegationInstructions(cfg, "") {
		t.Fatal("declared roles must render the same under any profile")
	}
}

func TestNormalizeProfile(t *testing.T) {
	cfg := partialProfileFixture()
	cases := []struct {
		name         string
		cfg          *Config
		in           string
		want         string
		wantDegraded bool
	}{
		{"empty is the active profile", cfg, "", "primary", false},
		{"known profile is kept", cfg, "partial", "partial", false},
		{"deleted profile degrades to active", cfg, "gone", "primary", true},
		{"no delegation block leaves it alone", &Config{}, "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, degraded := tc.cfg.NormalizeProfile(tc.in)
			if got != tc.want || degraded != tc.wantDegraded {
				t.Fatalf("NormalizeProfile(%q) = %q, %v; want %q, %v", tc.in, got, degraded, tc.want, tc.wantDegraded)
			}
		})
	}
}

func TestNormalizeProfileDisabledDelegationLeavesNameAlone(t *testing.T) {
	cfg := partialProfileFixture()
	cfg.Delegation.SetEnabled(false)
	if got, degraded := cfg.NormalizeProfile(""); got != "" || degraded {
		t.Fatalf("NormalizeProfile = %q, %v", got, degraded)
	}
}

func TestSourceFilesListsTemplatesFileAndFollowCache(t *testing.T) {
	cfg := &Config{HomePath: "/home/leo"}
	if got := cfg.SourceFiles(); len(got) != 0 {
		t.Fatalf("plain config has no source files, got %v", got)
	}
	cfg.TemplatesFile = "shared.yaml"
	cfg.Follow = &FollowConfig{Host: "lead"}
	want := []string{"/home/leo/shared.yaml", "/home/leo/state/follow-cache.json"}
	if got := cfg.SourceFiles(); !slices.Equal(got, want) {
		t.Fatalf("SourceFiles = %v, want %v", got, want)
	}
}
