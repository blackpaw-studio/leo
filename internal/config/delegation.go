package config

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"sort"
	"strings"

	"github.com/blackpaw-studio/leo/internal/harness"
	"gopkg.in/yaml.v3"
)

// ErrDelegationNotConfigured indicates that config has no delegation block.
var ErrDelegationNotConfigured = errors.New("delegation is not configured")

// ErrDelegationDisabled indicates that delegation.enabled is false: profiles
// are kept, but role dispatch and prompt injection are off.
var ErrDelegationDisabled = errors.New(`delegation is disabled (enable it with "leo delegation enable" or the web Delegation page)`)

// namePattern restricts config entity names (tasks, templates, hosts,
// delegation roles and profiles, ...) to a URL- and filesystem-path friendly
// character set. Without it a name containing "/", "#" or "?" creates entries
// no web route can address, and task names flow into prompt file paths
// (prompts/<name>.md) where "../x" would escape the workspace.
var namePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// ValidName reports whether name is safe as a config map key that may also be
// embedded in URLs and filesystem paths: non-empty, limited to letters,
// digits, dot, underscore and dash, and not the traversal names "." or "..".
// It is the single name validator shared by config validation, CLI and web.
func ValidName(name string) bool {
	if name == "." || name == ".." {
		return false
	}
	return namePattern.MatchString(name)
}

// Model sources reported by Resolution.ModelSource.
const (
	ModelSourceRequest  = "request"
	ModelSourceProfile  = "profile"
	ModelSourceTemplate = "template"
	ModelSourceDefault  = "default"
)

// DelegationConfig maps stable work roles to templates by profile.
type DelegationConfig struct {
	// Enabled is the global switch. Absent means on, so configs written
	// before the switch existed keep delegating.
	Enabled       *bool               `yaml:"enabled,omitempty"`
	Roles         map[string]RoleSpec `yaml:"roles,omitempty"`
	ActiveProfile string              `yaml:"active_profile"`
	Profiles      map[string]Profile  `yaml:"profiles"`
	// HideNativeAgents lists the Claude Code agent types (bare names, no
	// plugin prefix) a bridged claude agent may not spawn while delegation
	// is on. Absent means DefaultHiddenNativeAgents; an explicit empty list
	// hides none.
	HideNativeAgents *[]string `yaml:"hide_native_agents,omitempty"`
}

// DefaultHiddenNativeAgents is the hide list used when the config sets none:
// the native agents that duplicate what delegation roles route.
var DefaultHiddenNativeAgents = []string{"implementer", "implementer-hard", "code-reviewer", "Explore", "Plan", "general-purpose"}

// HiddenNativeAgents returns the agent types hidden while delegation is on:
// the configured list, or DefaultHiddenNativeAgents when none is set. Nil
// for a nil config.
func (d *DelegationConfig) HiddenNativeAgents() []string {
	if d == nil {
		return nil
	}
	if d.HideNativeAgents == nil {
		return append([]string(nil), DefaultHiddenNativeAgents...)
	}
	return append([]string{}, (*d.HideNativeAgents)...)
}

// SetHiddenNativeAgents records the hide list explicitly (empty hides none).
func (d *DelegationConfig) SetHiddenNativeAgents(names []string) {
	list := append([]string{}, names...)
	d.HideNativeAgents = &list
}

// IsEnabled reports whether delegation is configured and switched on.
func (d *DelegationConfig) IsEnabled() bool {
	return d != nil && (d.Enabled == nil || *d.Enabled)
}

// SetEnabled records the global switch explicitly.
func (d *DelegationConfig) SetEnabled(on bool) {
	d.Enabled = &on
}

// RoleSpec describes the profile-independent purpose of a role.
type RoleSpec struct {
	UseFor string `yaml:"use_for,omitempty"`
}

// Profile is one routing policy.
type Profile struct {
	Description string                `yaml:"description,omitempty"`
	Roles       map[string]RoleTarget `yaml:"roles"`
}

// RoleTarget selects a template, with optional launch overrides.
type RoleTarget struct {
	Template string `yaml:"template"`
	Model    string `yaml:"model,omitempty"`
	Effort   string `yaml:"effort,omitempty"`
}

func (r *RoleTarget) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		if value.Tag != "!!str" {
			return fmt.Errorf("role target must be a template string or mapping")
		}
		r.Template = value.Value
		r.Model, r.Effort = "", ""
		return nil
	}
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("role target must be a template string or mapping")
	}
	var raw map[string]yaml.Node
	if err := value.Decode(&raw); err != nil {
		return err
	}
	for key := range raw {
		if key != "template" && key != "model" && key != "effort" {
			return fmt.Errorf("unknown role target key %q", key)
		}
	}
	var target struct {
		Template string `yaml:"template"`
		Model    string `yaml:"model"`
		Effort   string `yaml:"effort"`
	}
	if err := value.Decode(&target); err != nil {
		return err
	}
	r.Template, r.Model, r.Effort = target.Template, target.Model, target.Effort
	return nil
}

func (r RoleTarget) MarshalYAML() (any, error) {
	if r.Model == "" && r.Effort == "" {
		return r.Template, nil
	}
	return struct {
		Template string `yaml:"template"`
		Model    string `yaml:"model,omitempty"`
		Effort   string `yaml:"effort,omitempty"`
	}{r.Template, r.Model, r.Effort}, nil
}

// Resolution is the resolved routing decision for one role.
type Resolution struct {
	Role     string `json:"role"`
	Profile  string `json:"profile"`
	Template string `json:"template"`
	// Model is only an explicit override (profile or request); dispatch passes
	// it through so an empty value still lets the template choose.
	Model string `json:"model"`
	// EffectiveModel is the model the dispatch will actually run with.
	EffectiveModel string `json:"effective_model"`
	// ModelSource says where EffectiveModel came from (ModelSource* consts).
	ModelSource string `json:"model_source"`
	Effort      string `json:"effort"`
	// Fallback is set when the effective profile did not map the role and it
	// resolved through the active profile.
	Fallback bool `json:"fallback,omitempty"`
}

// WithOverrides applies explicit dispatch values over profile values.
func (r Resolution) WithOverrides(model, effort string) Resolution {
	if model != "" {
		r.Model, r.EffectiveModel, r.ModelSource = model, model, ModelSourceRequest
	}
	if effort != "" {
		r.Effort = effort
	}
	return r
}

// ResolveRole performs an exact role lookup in profile, falling back to the
// active profile for a role the profile does not map. An empty profile means
// the active profile. Resolution.Profile is the effective profile asked for;
// Fallback marks a role that came from the active profile instead.
func (c *Config) ResolveRole(profile, role string) (Resolution, error) {
	if c.Delegation == nil {
		return Resolution{}, ErrDelegationNotConfigured
	}
	if !c.Delegation.IsEnabled() {
		return Resolution{}, ErrDelegationDisabled
	}
	d := c.Delegation
	active, err := c.activeProfile()
	if err != nil {
		return Resolution{}, err
	}
	if profile == "" {
		profile = d.ActiveProfile
	}
	chosen, ok := d.Profiles[profile]
	if !ok {
		// An invalid lead profile is treated as mapping nothing, so every
		// role falls back to the active profile.
		if !c.isInvalidLead(KindProfile, profile) {
			return Resolution{}, fmt.Errorf("delegation profile %q does not exist", profile)
		}
	}
	target, found := chosen.Roles[role]
	fallback := false
	if !found && profile != d.ActiveProfile {
		target, found = active.Roles[role]
		fallback = found
	}
	if !found {
		mapped := sortedRoleNames(active.Roles)
		return Resolution{}, fmt.Errorf("role %q is not mapped in active delegation profile %q (mapped: %s)", role, d.ActiveProfile, strings.Join(mapped, ", "))
	}
	effective, source := c.RoleTargetModel(target)
	return Resolution{Role: role, Profile: profile, Fallback: fallback, Template: target.Template, Model: target.Model, EffectiveModel: effective, ModelSource: source, Effort: target.Effort}, nil
}

// NormalizeProfile turns a recorded or requested profile name into the
// concrete one to route under: "" becomes the active profile, and a profile
// that no longer exists degrades to the active one (degraded is true). With
// delegation unconfigured or off the name is returned untouched.
func (c *Config) NormalizeProfile(name string) (resolved string, degraded bool) {
	d := c.Delegation
	if d == nil || !d.IsEnabled() {
		return name, false
	}
	if name == "" {
		return d.ActiveProfile, false
	}
	if hasProfile(d.Profiles, name) || c.isInvalidLead(KindProfile, name) {
		return name, false
	}
	return d.ActiveProfile, true
}

// activeProfile returns the active profile, or the invalid-lead / missing
// error ResolveRole has always reported for it.
func (c *Config) activeProfile() (Profile, error) {
	d := c.Delegation
	p, ok := d.Profiles[d.ActiveProfile]
	if ok {
		return p, nil
	}
	if err := c.invalidEntry(KindProfile, d.ActiveProfile); err != nil {
		return Profile{}, err
	}
	return Profile{}, fmt.Errorf("active delegation profile %q does not exist", d.ActiveProfile)
}

// RoleTargetModel reports the model a role target runs with and its source:
// the profile override, else the template's model, else the inherited default.
func (c *Config) RoleTargetModel(target RoleTarget) (string, string) {
	if target.Model != "" {
		return target.Model, ModelSourceProfile
	}
	tmpl, ok := c.Templates[target.Template]
	if ok && tmpl.Model != "" {
		return tmpl.Model, ModelSourceTemplate
	}
	return c.TemplateModel(tmpl), ModelSourceDefault
}

// DelegationWarnings reports mappings without a declared role. It intentionally
// does nothing when roles are omitted, because then profile roles are canonical.
func (c *Config) DelegationWarnings() []string {
	if c.Delegation == nil || c.Delegation.Roles == nil {
		return nil
	}
	var warnings []string
	for _, profileName := range sortedProfileNames(c.Delegation.Profiles) {
		for _, role := range sortedRoleNames(c.Delegation.Profiles[profileName].Roles) {
			if _, ok := c.Delegation.Roles[role]; !ok {
				warnings = append(warnings, fmt.Sprintf("delegation.profiles.%s.roles.%s is not declared in delegation.roles", profileName, role))
			}
		}
	}
	return warnings
}

// TemplateDelegationProfile returns the delegation profile the named template
// selects, or "" for the global default: an unknown template, a template that
// sets none, or one naming a follow-lead profile isolated as invalid.
func (c *Config) TemplateDelegationProfile(template string) string {
	return c.DelegationProfileOf(c.Templates[template])
}

// DelegationProfileOf is TemplateDelegationProfile for a template value.
func (c *Config) DelegationProfileOf(tmpl TemplateConfig) string {
	profile := tmpl.DelegationProfile
	if profile == "" || c.isInvalidLead(KindProfile, profile) {
		return ""
	}
	return profile
}

func hasProfile(profiles map[string]Profile, name string) bool {
	_, ok := profiles[name]
	return ok
}

// TemplatesUsingProfile lists, sorted, the templates whose delegation_profile
// names profile.
func (c *Config) TemplatesUsingProfile(profile string) []string {
	var names []string
	for _, name := range sortedRoleNames(c.Templates) {
		if c.Templates[name].DelegationProfile == profile {
			names = append(names, name)
		}
	}
	return names
}

// validateTemplateDelegationProfiles checks every template's delegation_profile
// names a configured profile.
func (c *Config) validateTemplateDelegationProfiles() []string {
	var errs []string
	for _, name := range sortedRoleNames(c.Templates) {
		profile := c.Templates[name].DelegationProfile
		if profile == "" || c.isInvalidLead(KindProfile, profile) {
			continue
		}
		if c.Delegation == nil || !hasProfile(c.Delegation.Profiles, profile) {
			errs = append(errs, fmt.Sprintf("templates.%s.delegation_profile %q does not exist", name, profile))
		}
	}
	return errs
}

func (c *Config) validateDelegation() []string {
	if c.Delegation == nil {
		return c.validateTemplateDelegationProfiles()
	}
	d := c.Delegation
	var errs []string
	if d.ActiveProfile == "" {
		errs = append(errs, "delegation.active_profile is required")
	}
	if len(d.Profiles) == 0 {
		errs = append(errs, "delegation.profiles must not be empty")
	}
	if d.ActiveProfile != "" && !c.isInvalidLead(KindProfile, d.ActiveProfile) {
		if _, ok := d.Profiles[d.ActiveProfile]; !ok {
			errs = append(errs, fmt.Sprintf("delegation.active_profile %q does not exist", d.ActiveProfile))
		}
	}
	for _, role := range sortedRoleNames(d.Roles) {
		if !ValidName(role) {
			errs = append(errs, fmt.Sprintf("delegation.roles.%q is not a valid name", role))
		}
	}
	if d.HideNativeAgents != nil {
		for _, name := range *d.HideNativeAgents {
			if !ValidName(name) {
				errs = append(errs, fmt.Sprintf("delegation.hide_native_agents %q is not a valid agent type", name))
			}
		}
	}
	for _, profileName := range sortedProfileNames(d.Profiles) {
		errs = append(errs, c.validateProfile(profileName, d.Profiles[profileName])...)
	}
	errs = append(errs, c.validateTemplateDelegationProfiles()...)
	if d.Roles != nil && d.ActiveProfile != "" {
		if profile, ok := d.Profiles[d.ActiveProfile]; ok {
			for _, role := range sortedRoleNames(d.Roles) {
				if _, ok := profile.Roles[role]; !ok {
					errs = append(errs, fmt.Sprintf("delegation.roles.%s is not mapped in active profile %s", role, d.ActiveProfile))
				}
			}
		}
	}
	return errs
}

// validateProfile checks one delegation profile; messages start with
// "delegation.profiles.<name>".
func (c *Config) validateProfile(profileName string, profile Profile) []string {
	var errs []string
	if !ValidName(profileName) {
		errs = append(errs, fmt.Sprintf("delegation.profiles.%q is not a valid name", profileName))
	}
	for _, role := range sortedRoleNames(profile.Roles) {
		target := profile.Roles[role]
		prefix := fmt.Sprintf("delegation.profiles.%s.roles.%s", profileName, role)
		if !ValidName(role) {
			errs = append(errs, fmt.Sprintf("%s is not a valid name", prefix))
			continue
		}
		if target.Template == "" {
			errs = append(errs, prefix+".template is required")
			continue
		}
		tmpl, ok := c.Templates[target.Template]
		if !ok {
			if !c.isInvalidLead(KindTemplate, target.Template) {
				errs = append(errs, fmt.Sprintf("%s.template %q does not exist", prefix, target.Template))
			}
			continue
		}
		h, err := harness.Get(c.TemplateHarness(tmpl))
		if err != nil {
			continue
		} // Existing validation reports the bad harness.
		if target.Model != "" {
			if err := h.ValidateModel(target.Model); err != nil {
				errs = append(errs, fmt.Sprintf("%s.model %v", prefix, err))
			}
		}
		if target.Effort != "" {
			validator, ok := h.(harness.EffortValidator)
			if !ok {
				errs = append(errs, fmt.Sprintf("%s.effort: effort not supported by harness %s", prefix, h.Name()))
			} else if err := validator.ValidateEffort(target.Effort); err != nil {
				errs = append(errs, fmt.Sprintf("%s.effort %v", prefix, err))
			}
		}
	}
	return errs
}

// RenderDelegationInstructions returns the prompt block for an agent whose
// delegation profile is profile ("" is the active profile). It lists role
// names and purposes only, never routing.
func RenderDelegationInstructions(cfg *Config, profile string) string {
	return renderDelegationInstructions(cfg, profile, delegationDispatchLine)
}

// RenderLegacyDelegationInstructions renders the block with the dispatch line
// leo used before model/effort overrides were allowed, as persisted agent
// records still carry it undelimited; only for recognizing that block.
func RenderLegacyDelegationInstructions(cfg *Config) string {
	return renderDelegationInstructions(cfg, "", legacyDelegationDispatchLine)
}

func renderDelegationInstructions(cfg *Config, profile, dispatchLine string) string {
	if cfg == nil || !cfg.Delegation.IsEnabled() {
		return ""
	}
	d := cfg.Delegation
	roles := sortedRoleNames(d.Roles)
	if d.Roles == nil {
		roles = sortedRoleNames(cfg.profileRoleUnion(profile))
	}
	var b strings.Builder
	b.WriteString("Delegation roles:\n")
	for _, role := range roles {
		b.WriteString("- ")
		b.WriteString(role)
		if spec, ok := d.Roles[role]; ok && spec.UseFor != "" {
			b.WriteString(": ")
			b.WriteString(spec.UseFor)
		}
		b.WriteByte('\n')
	}
	b.WriteString(dispatchLine)
	b.WriteString("Call `leo_delegation` if a role you expect is missing.\n")
	return b.String()
}

// VisibleRoles lists, sorted, the role names visible under profile ("" is the
// active profile): its own plus the active profile's. Nil without delegation.
func (c *Config) VisibleRoles(profile string) []string {
	if c.Delegation == nil {
		return nil
	}
	return sortedRoleNames(c.profileRoleUnion(profile))
}

// profileRoleUnion is the role set visible under profile: its own roles plus
// the active profile's, which every role falls back to.
func (c *Config) profileRoleUnion(profile string) map[string]RoleTarget {
	d := c.Delegation
	union := map[string]RoleTarget{}
	maps.Copy(union, d.Profiles[d.ActiveProfile].Roles)
	if profile != "" && profile != d.ActiveProfile {
		maps.Copy(union, d.Profiles[profile].Roles)
	}
	return union
}

// RenderDelegationStatus returns a deterministic routing table for profile
// ("" is the active profile). A non-active profile adds a fallback column
// marking roles that resolved through the active profile.
func RenderDelegationStatus(cfg *Config, profile string) string {
	if cfg == nil || cfg.Delegation == nil {
		return ""
	}
	if !cfg.Delegation.IsEnabled() {
		return ErrDelegationDisabled.Error() + "\n"
	}
	d := cfg.Delegation
	if profile == "" {
		profile = d.ActiveProfile
	}
	if _, ok := d.Profiles[profile]; !ok {
		return ""
	}
	showFallback := profile != d.ActiveProfile
	var b strings.Builder
	b.WriteString("profile\trole\ttemplate\tmodel\tmodel_source\teffort")
	if showFallback {
		b.WriteString("\tfallback")
	}
	b.WriteByte('\n')
	for _, role := range sortedRoleNames(cfg.profileRoleUnion(profile)) {
		res, err := cfg.ResolveRole(profile, role)
		if err != nil {
			continue
		}
		fmt.Fprintf(&b, "%s\t%s\t%s\t%s\t%s\t%s", res.Profile, role, res.Template, res.EffectiveModel, res.ModelSource, res.Effort)
		if showFallback {
			b.WriteString("\t" + yesNo(res.Fallback))
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func yesNo(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

func sortedRoleNames[T any](m map[string]T) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
func sortedProfileNames(m map[string]Profile) []string { return sortedRoleNames(m) }

// DiffProfiles reports deterministic role-routing changes from a to b.
func DiffProfiles(a, b Profile) []string {
	roles := map[string]struct{}{}
	for role := range a.Roles {
		roles[role] = struct{}{}
	}
	for role := range b.Roles {
		roles[role] = struct{}{}
	}
	var changes []string
	for _, role := range sortedRoleNames(roles) {
		if a.Roles[role] != b.Roles[role] {
			changes = append(changes, role)
		}
	}
	return changes
}

// HasRole reports whether name is declared in roles or mapped in any profile.
// Adds and renames check this so they can never merge into existing routing.
func (d *DelegationConfig) HasRole(name string) bool {
	if _, ok := d.Roles[name]; ok {
		return true
	}
	for _, p := range d.Profiles {
		if _, ok := p.Roles[name]; ok {
			return true
		}
	}
	return false
}

// IsReadOnlyRole reports whether role is one of the stable read-only roles:
// explore, plan, review, or a review sub-role such as review.security. A
// role's template is user-chosen and the harnesses share no write-permission
// signal (codex sandbox, claude permission mode, opencode), so the role name
// is the one contract that holds across all of them.
func IsReadOnlyRole(role string) bool {
	switch role {
	case "explore", "plan", "review":
		return true
	}
	return strings.HasPrefix(role, "review.")
}

// delegationDispatchLine is how the rendered block tells an agent to dispatch.
// legacyDelegationDispatchLine is the line every undelimited (pre-delimiter)
// block was rendered with; frozen so those blocks can still be matched.
const legacyDelegationDispatchLine = "Dispatch with `leo_dispatch(role: …)`; do not pick templates or models yourself.\n"

const delegationDispatchLine = "Dispatch with `leo_dispatch(role: …)`; you may override `model` and `effort` per dispatch when the task warrants it, but pick a template directly only when the user names one.\n"
