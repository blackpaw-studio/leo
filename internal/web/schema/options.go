package schema

import (
	"sort"

	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/harness"
	"github.com/blackpaw-studio/leo/internal/harness/claude"
)

// Option is one <option> in a KindSelect control.
type Option struct{ Value, Label string }

// OptionSources resolves named option lists against a loaded config. Agents
// is injected because listing claude sub-agents shells out (see web.Server).
type OptionSources struct {
	Cfg    *config.Config
	Agents func() []string
}

// For returns the options for a registry Options name. Unknown names panic:
// a typo in the registry should fail loudly in tests, not render empty.
func (o OptionSources) For(name string) []Option {
	opts := o.TryFor(name)
	if opts == nil {
		panic("schema: unknown options source " + name)
	}
	return opts
}

// TryFor resolves a named source like For but returns nil for unknown
// names. Harness OptionField.Source values are loose by-name hints, so
// unresolvable ones must fall back to a plain control, not panic.
func (o OptionSources) TryFor(name string) []Option {
	switch name {
	case "harnesses":
		return namedKeys(harness.Names(), "inherit")
	case "permission_modes":
		return []Option{{"", "inherit"}, {"default", "default"}, {"acceptEdits", "acceptEdits"},
			{"auto", "auto"}, {"bypassPermissions", "bypassPermissions"},
			{"dontAsk", "dontAsk"}, {"plan", "plan"}}
	case "runtimes":
		return []Option{{"oneshot", "oneshot"}, {"persistent", "persistent"}}
	case "task_sessions":
		return []Option{{"", "inherit"}, {"resume", "resume"}, {"fresh", "fresh"}}
	case "default_sessions":
		return []Option{{"", "resume (built-in)"}, {"resume", "resume"}, {"fresh", "fresh"}}
	case "dispatch_confinements":
		return []Option{{"", "warn (built-in)"}, {"off", "off"}, {"warn", "warn"}, {"enforce", "enforce"}}
	case "dispatch_placements":
		return []Option{{"", "default"}, {"pane", "pane"}, {"window", "window"}, {"background", "background"}}
	case "isolations":
		return []Option{{"", "none"}, {"worktree", "worktree"}}
	case "delegation_profiles":
		return namedKeys(delegationProfileNames(o.Cfg), "None (use active profile)")
	case "templates":
		return namedKeys(keysOf(o.Cfg.Templates), "none")
	case "agents":
		var names []string
		if o.Agents != nil {
			names = o.Agents()
		}
		return namedKeys(names, "none")
	}
	return nil
}

func delegationProfileNames(cfg *config.Config) []string {
	if cfg == nil || cfg.Delegation == nil {
		return nil
	}
	return keysOf(cfg.Delegation.Profiles)
}

func keysOf[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func namedKeys(keys []string, emptyLabel string) []Option {
	opts := []Option{{"", emptyLabel}}
	for _, k := range keys {
		opts = append(opts, Option{k, k})
	}
	return opts
}

// ModelSuggestions returns datalist suggestions for the model input under
// the given harness. Claude's list comes straight from the adapter (no more
// keep-in-sync copy). Every harness's model field is free-form — a datalist
// suggests, it does not constrain, which is what lets a user type a model
// released after this leo build.
func ModelSuggestions(harnessName string) []Option {
	if harnessName != "claude" {
		return nil
	}
	var opts []Option
	for _, m := range claude.SuggestedModels() {
		opts = append(opts, Option{m, m})
	}
	return opts
}

// ModelPlaceholder returns the format hint shown in an empty model input.
// Claude returns "" so the standard "inherit: <model>" placeholder wins.
func ModelPlaceholder(harnessName string) string {
	switch harnessName {
	case "codex":
		return "e.g. gpt-5.3-codex"
	case "opencode":
		return "provider/model, e.g. anthropic/claude-sonnet-5"
	case "antigravity":
		return "e.g. gemini-3.1-pro-low"
	case "pi":
		return "provider/model, e.g. anthropic/claude-sonnet-5"
	}
	return ""
}
