package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveTurnSnapshots(t *testing.T) {
	on, off := true, false
	for _, tc := range []struct {
		name               string
		defaults, template *bool
		want               bool
	}{
		{"unset is on", nil, nil, true},
		{"defaults off", &off, nil, false},
		{"defaults on", &on, nil, true},
		{"template off", nil, &off, false},
		{"template off over defaults on", &on, &off, false},
		{"template on over defaults off", &off, &on, true},
	} {
		cfg := &Config{Defaults: DefaultsConfig{TurnSnapshots: tc.defaults}}
		if got := cfg.ResolveTurnSnapshots(TemplateConfig{TurnSnapshots: tc.template}); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// An explicit false must survive every way a template travels: it is the off
// switch, and dropping it would turn snapshots back on.
func TestTurnSnapshotsOffSurvivesSharingAndFollowing(t *testing.T) {
	dir := t.TempDir()
	leo := writeFile(t, dir, "leo.yaml", "templates_file: shared.yaml\ndefaults:\n  turn_snapshots: false\n")
	shared := writeFile(t, dir, "shared.yaml", "templates:\n  off:\n    turn_snapshots: false\n  on:\n    turn_snapshots: true\n  unset:\n    model: opus\n")
	cfg, err := Load(leo)
	if err != nil {
		t.Fatal(err)
	}
	// An edit elsewhere in the entry rewrites it.
	off := cfg.Templates["off"]
	off.Model = "sonnet"
	cfg.Templates["off"] = off
	if err := Save(leo, cfg); err != nil {
		t.Fatal(err)
	}

	saved, err := os.ReadFile(shared)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(saved), "turn_snapshots: false") || strings.Count(string(saved), "turn_snapshots") != 2 {
		t.Errorf("shared file after save:\n%s", saved)
	}
	export, err := BuildFollowExport(filepath.Join(dir, "leo.yaml"), "v1")
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(export)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseFollowExport(data)
	if err != nil {
		t.Fatal(err)
	}
	sections, err := parsed.decodeSections()
	if err != nil {
		t.Fatal(err)
	}
	if d := sections.defaults.TurnSnapshots; d == nil || *d {
		t.Errorf("followed defaults.turn_snapshots = %v, want an explicit false", d)
	}
	follower := &Config{}
	for name, want := range map[string]bool{"off": false, "on": true, "unset": true} {
		if got := follower.ResolveTurnSnapshots(sections.templates[name]); got != want {
			t.Errorf("followed template %s resolves to %v, want %v", name, got, want)
		}
	}
}
