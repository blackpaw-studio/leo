package leomcp

import (
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/config"
)

// profileFixture declares no roles, so each profile's own mappings are what
// an agent can see: "p" maps implement, "extra" maps a role only it has.
func profileFixture() *config.Config {
	return &config.Config{Web: config.WebConfig{Enabled: true}, Delegation: &config.DelegationConfig{
		ActiveProfile: "p",
		Profiles: map[string]config.Profile{
			"p":     {Roles: map[string]config.RoleTarget{"implement": {Template: "t"}}},
			"extra": {Roles: map[string]config.RoleTarget{"scout": {Template: "t"}}},
		},
	}}
}

func TestDelegationBlockForTemplateProfileListsTheUnionOfRoles(t *testing.T) {
	cfg := profileFixture()
	for name, got := range map[string]string{
		"block":   DelegationBlock(cfg, "extra"),
		"nudge":   LeoNudge(cfg, "extra"),
		"section": DelegationSection(cfg, "extra"),
	} {
		for _, role := range []string{"- implement\n", "- scout\n"} {
			if !strings.Contains(got, role) {
				t.Fatalf("%s missing %q: %s", name, role, got)
			}
		}
	}
	if strings.Contains(DelegationBlock(cfg, ""), "scout") {
		t.Fatal("the default profile's block must not list another profile's roles")
	}
}

func TestStripDelegationBlockRemovesAProfileBlock(t *testing.T) {
	cfg := profileFixture()
	nudge := LeoNudge(cfg, "extra")
	want := LeoNudge(&config.Config{Web: config.WebConfig{Enabled: true}}, "")
	if got := StripDelegationBlock(nudge, cfg); got != want {
		t.Fatalf("stripped = %q, want %q", got, want)
	}
}
