package config

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/rivo/uniseg"
	"gopkg.in/yaml.v3"
)

// Agent appearance (docs/configuration/appearance.md): an optional emoji and
// color per agent, set by hand on the agent's record or by the ordered
// appearance_rules here. Colors are palette names; each app maps a name to its
// own light and dark shade.

// appearancePalette is the fixed set of color names, in display order.
var appearancePalette = []string{"red", "orange", "yellow", "green", "teal", "blue", "indigo", "purple", "pink", "gray"}

// AppearancePalette returns the palette's color names, a fresh copy each call.
func AppearancePalette() []string { return slices.Clone(appearancePalette) }

// The agent facts a rule can test.
const (
	AppearanceFieldName         = "name"
	AppearanceFieldEnvironments = "environments"
	AppearanceFieldTemplate     = "template"
	AppearanceFieldHarness      = "harness"
)

// The comparisons a rule can make. For environments, is and contains test
// list membership, and starts_with and glob match when any element does.
const (
	AppearanceOpIs         = "is"
	AppearanceOpContains   = "contains"
	AppearanceOpStartsWith = "starts_with"
	AppearanceOpGlob       = "glob"
)

var (
	appearanceFields = []string{AppearanceFieldName, AppearanceFieldEnvironments, AppearanceFieldTemplate, AppearanceFieldHarness}
	appearanceOps    = []string{AppearanceOpIs, AppearanceOpContains, AppearanceOpStartsWith, AppearanceOpGlob}
)

// MaxAppearanceEmojiBytes caps an emoji's UTF-8 length, so a single
// pathological grapheme cluster (a base with hundreds of combining marks)
// cannot ride along as "one emoji".
const MaxAppearanceEmojiBytes = 64

// MaxAppearanceSectionLength caps a rule's section name in characters. It
// equals sidebarlayout.MaxNameLength (a test pins the two together), since
// the daemon files the agent under a section of that name.
const MaxAppearanceSectionLength = 40

// AppearanceCondition is a rule's test: Field Op Value, case-sensitive.
type AppearanceCondition struct {
	Field string `yaml:"field" json:"field"`
	Op    string `yaml:"op" json:"op"`
	Value string `yaml:"value" json:"value"`
}

// AppearanceRule sets a color, an emoji, a sidebar section, or any mix on
// every agent its condition matches. A rule that does not decode is kept as its raw YAML (see
// UnmarshalYAML) so a hand-edit mistake never fails Load.
type AppearanceRule struct {
	When  AppearanceCondition `yaml:"when" json:"when"`
	Color string              `yaml:"color,omitempty" json:"color,omitempty"`
	Emoji string              `yaml:"emoji,omitempty" json:"emoji,omitempty"`
	// Section names the sidebar section a newly created agent is filed under
	// (docs/configuration/appearance.md); it is applied once, at creation.
	Section string `yaml:"section,omitempty" json:"section,omitempty"`

	// raw is the rule's YAML exactly as loaded when it did not decode; it is
	// re-marshalled unchanged. malformed is the reason reported for it, and
	// wholeList marks the one entry standing for an appearance_rules value
	// that was not a list at all.
	raw       *yaml.Node
	malformed string
	wholeList bool
}

// appearanceRuleFields is AppearanceRule without its YAML methods.
type appearanceRuleFields struct {
	When    AppearanceCondition `yaml:"when"`
	Color   string              `yaml:"color,omitempty"`
	Emoji   string              `yaml:"emoji,omitempty"`
	Section string              `yaml:"section,omitempty"`
}

// UnmarshalYAML decodes a rule leniently: a structurally wrong rule (a string
// where the when map belongs, say) keeps its raw node and is marked
// malformed instead of failing the whole config's Load, which would block
// the daemon's boot or reload. Validate still reports it.
func (r *AppearanceRule) UnmarshalYAML(node *yaml.Node) error {
	var f appearanceRuleFields
	if err := node.Decode(&f); err != nil {
		*r = AppearanceRule{When: f.When, Color: f.Color, Emoji: f.Emoji, Section: f.Section, raw: node,
			malformed: fmt.Sprintf("rule is malformed (line %d): want when: {field, op, value} plus a color, an emoji and/or a section, all strings", node.Line)}
		return nil
	}
	*r = AppearanceRule{When: f.When, Color: f.Color, Emoji: f.Emoji, Section: f.Section}
	return nil
}

// MarshalYAML writes a malformed rule back exactly as it was loaded.
func (r AppearanceRule) MarshalYAML() (any, error) {
	if r.raw != nil {
		return r.raw, nil
	}
	return appearanceRuleFields{When: r.When, Color: r.Color, Emoji: r.Emoji, Section: r.Section}, nil
}

// Problem is why the rule is invalid, or "" when it is valid. An invalid rule
// never matches. The first problem found is the one reported.
func (r AppearanceRule) Problem() string {
	if r.malformed != "" {
		return r.malformed
	}
	switch {
	case !slices.Contains(appearanceFields, r.When.Field):
		return fmt.Sprintf("field %q must be one of %s", r.When.Field, strings.Join(appearanceFields, ", "))
	case !slices.Contains(appearanceOps, r.When.Op):
		return fmt.Sprintf("op %q must be one of %s", r.When.Op, strings.Join(appearanceOps, ", "))
	case r.When.Value == "":
		return "value is required"
	case r.When.Op == AppearanceOpGlob && strings.ContainsAny(r.When.Value, `[]\`):
		return fmt.Sprintf("glob %q may only use the * and ? wildcards", r.When.Value)
	case r.Color == "" && r.Emoji == "" && strings.TrimSpace(r.Section) == "":
		return "rule must set a color, an emoji, or a section"
	}
	if r.Color != "" {
		if err := ValidateAppearanceColor(r.Color); err != nil {
			return err.Error()
		}
	}
	if r.Emoji != "" {
		if err := ValidateAppearanceEmoji(r.Emoji); err != nil {
			return err.Error()
		}
	}
	if r.Section != "" {
		if err := ValidateAppearanceSection(r.Section); err != nil {
			return err.Error()
		}
	}
	return ""
}

// AppearanceRuleList is the ordered appearance_rules list. Like a rule, the
// list itself decodes leniently: a value that is not a list loads as one
// malformed entry and is written back unchanged.
type AppearanceRuleList []AppearanceRule

// UnmarshalYAML decodes each rule leniently (see AppearanceRule).
func (l *AppearanceRuleList) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.AliasNode && node.Alias != nil {
		node = node.Alias
	}
	switch {
	case node.Kind == yaml.ScalarNode && node.Tag == "!!null":
		*l = nil
		return nil
	case node.Kind != yaml.SequenceNode:
		*l = AppearanceRuleList{{raw: node, wholeList: true, malformed: fmt.Sprintf("appearance_rules must be a list of rules (line %d)", node.Line)}}
		return nil
	}
	rules := make(AppearanceRuleList, 0, len(node.Content))
	for _, item := range node.Content {
		var r AppearanceRule
		if err := item.Decode(&r); err != nil {
			return err
		}
		rules = append(rules, r)
	}
	*l = rules
	return nil
}

// MarshalYAML writes a list that did not load as a list back unchanged.
func (l AppearanceRuleList) MarshalYAML() (any, error) {
	if len(l) == 1 && l[0].wholeList {
		return l[0].raw, nil
	}
	return []AppearanceRule(l), nil
}

// AppearanceRuleError is one invalid rule: its 0-based index and why.
type AppearanceRuleError struct {
	Index  int    `json:"index"`
	Reason string `json:"reason"`
}

// Errors lists every invalid rule in order; empty (never nil) when all are
// valid.
func (l AppearanceRuleList) Errors() []AppearanceRuleError {
	out := []AppearanceRuleError{}
	for i, r := range l {
		if p := r.Problem(); p != "" {
			out = append(out, AppearanceRuleError{Index: i, Reason: p})
		}
	}
	return out
}

// AppearanceRuleWarnings reports every invalid rule as
// "appearance_rules[i]: reason". It is a warning, not a Validate error: a bad
// rule is only skipped when resolving, so it must not stop `leo service
// start`, `leo run` or a config API write. PUT /appearance/rules refuses one.
func (c *Config) AppearanceRuleWarnings() []string {
	var warnings []string
	for _, e := range c.EffectiveAppearanceRules().Errors() {
		warnings = append(warnings, fmt.Sprintf("appearance_rules[%d]: %s", e.Index, e.Reason))
	}
	return warnings
}

// ValidateAppearanceColor checks that color is a palette name.
func ValidateAppearanceColor(color string) error {
	if !slices.Contains(appearancePalette, color) {
		return fmt.Errorf("color %q is not in the palette (%s)", color, strings.Join(appearancePalette, ", "))
	}
	return nil
}

// ValidateAppearanceEmoji checks that emoji is exactly one grapheme cluster of
// at most MaxAppearanceEmojiBytes bytes.
func ValidateAppearanceEmoji(emoji string) error {
	if len(emoji) > MaxAppearanceEmojiBytes || uniseg.GraphemeClusterCount(emoji) != 1 {
		return fmt.Errorf("emoji %q must be a single emoji (one grapheme cluster of at most %d bytes)", emoji, MaxAppearanceEmojiBytes)
	}
	return nil
}

// ValidateAppearanceSection checks that a section name, once trimmed, is 1 to
// MaxAppearanceSectionLength characters.
func ValidateAppearanceSection(section string) error {
	n := utf8.RuneCountInString(strings.TrimSpace(section))
	if n == 0 || n > MaxAppearanceSectionLength {
		return fmt.Errorf("section must be at most %d characters and not blank", MaxAppearanceSectionLength)
	}
	return nil
}

// LocalAppearanceRules returns leo.yaml's own appearance_rules and whether the
// key is present.
func (c *Config) LocalAppearanceRules() (AppearanceRuleList, bool) {
	if c.AppearanceRules == nil {
		return nil, false
	}
	return *c.AppearanceRules, true
}

// Where the effective appearance_rules list comes from.
const (
	AppearanceRulesSourceLead  = "lead"
	AppearanceRulesSourceLocal = "local"
)

// EffectiveAppearanceRules is the list in force: leo.yaml's own when the key
// is present (an empty list included), otherwise the lead's list on a
// follower, otherwise nil. The agent's rule:<i> source indexes this list.
func (c *Config) EffectiveAppearanceRules() AppearanceRuleList {
	if rules, ok := c.LocalAppearanceRules(); ok {
		return rules
	}
	if c.follow != nil {
		return c.follow.leadAppearance
	}
	return nil
}

// AppearanceRulesSource says which list EffectiveAppearanceRules returns:
// "lead" on a follower with no local appearance_rules key, else "local".
func (c *Config) AppearanceRulesSource() string {
	if _, ok := c.LocalAppearanceRules(); !ok && c.Follow != nil {
		return AppearanceRulesSourceLead
	}
	return AppearanceRulesSourceLocal
}

// decodeLeadAppearance decodes the export's appearance_rules leniently: a bad
// rule, or a value that is not a list, loads as a malformed entry that
// resolution skips and Validate reports, never as a failed pull.
func decodeLeadAppearance(v any) (AppearanceRuleList, error) {
	if v == nil {
		return nil, nil
	}
	node, err := jsonToNode(v)
	if err != nil {
		return nil, err
	}
	var list AppearanceRuleList
	if err := node.Decode(&list); err != nil {
		return nil, err
	}
	return list, nil
}
