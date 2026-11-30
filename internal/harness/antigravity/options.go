package antigravity

import (
	"fmt"
	"sort"
	"strings"

	"github.com/blackpaw-studio/leo/internal/harness"
)

// harness_options keys accepted by the antigravity adapter, in render order.
var optionKeys = []string{"mode", "skip_permissions", "add_dirs"}

var validModes = []string{"accept-edits", "auto", "plan"}

// modePlan is agy's planning mode, forced for read-only launches.
const modePlan = "plan"

// Options carries the antigravity-specific knobs.
type Options struct {
	Mode            string   // "" = agy default; else --mode <Mode>
	SkipPermissions bool     // --dangerously-skip-permissions
	AddDirs         []string // each becomes --add-dir <dir>
}

// DecodeOptions strictly decodes a harness_options map into Options. Keys are
// processed in sorted order so multi-error maps fail deterministically.
func (Antigravity) DecodeOptions(raw map[string]any) (any, error) {
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var o Options
	for _, key := range keys {
		if err := decodeOption(&o, key, raw[key]); err != nil {
			return nil, err
		}
	}
	return o, nil
}

func decodeOption(o *Options, key string, val any) error {
	switch key {
	case "mode":
		s, ok := val.(string)
		if !ok {
			return fmt.Errorf("option %q must be a string, got %T", key, val)
		}
		if s != "" && !contains(validModes, s) {
			return fmt.Errorf("mode %q is not valid (use accept-edits, auto, or plan)", s)
		}
		o.Mode = s
	case "skip_permissions":
		b, ok := val.(bool)
		if !ok {
			return fmt.Errorf("option %q must be a bool, got %T", key, val)
		}
		o.SkipPermissions = b
	case "add_dirs":
		dirs, err := stringList(key, val)
		if err != nil {
			return err
		}
		o.AddDirs = dirs
	default:
		return fmt.Errorf("unknown option %q (valid: %s)", key, strings.Join(optionKeys, ", "))
	}
	return nil
}

func stringList(key string, val any) ([]string, error) {
	var items []any
	switch v := val.(type) {
	case []any:
		items = v
	case []string:
		for _, s := range v {
			items = append(items, s)
		}
	default:
		return nil, fmt.Errorf("option %q must be a list of strings, got %T", key, val)
	}
	out := make([]string, 0, len(items))
	for i, it := range items {
		s, ok := it.(string)
		if !ok {
			return nil, fmt.Errorf("option %q must be a list of strings, got %T at index %d", key, it, i)
		}
		if s == "" {
			return nil, fmt.Errorf("option %q entry %d is empty", key, i)
		}
		out = append(out, s)
	}
	return out, nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// OptionsSchema describes the antigravity harness_options for web forms.
func (Antigravity) OptionsSchema() []harness.OptionField {
	return []harness.OptionField{
		{Key: "mode", Label: "Mode", Type: harness.OptionEnum, EnumValues: append([]string(nil), validModes...),
			Help: "agy execution mode (--mode). Read-only dispatches always run in plan mode"},
		{Key: "skip_permissions", Label: "Skip permissions", Type: harness.OptionBool,
			Help: "auto-approve every tool permission request (--dangerously-skip-permissions). " +
				"agy has no approval cards in leo, so unattended agents need this"},
		{Key: "add_dirs", Label: "Extra directories", Type: harness.OptionStringList,
			Help: "extra directories added to the agy workspace (--add-dir)"},
	}
}
