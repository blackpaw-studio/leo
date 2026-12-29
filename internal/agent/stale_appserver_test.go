package agent

import (
	"slices"
	"testing"

	"github.com/blackpaw-studio/leo/internal/agentstore"
	"github.com/blackpaw-studio/leo/internal/config"
	codexharness "github.com/blackpaw-studio/leo/internal/harness/codex"
)

// Toggling codex's app_server option changes no argv, so the env key is all
// that can show the agent as stale — including on a legacy record, whose
// stored env is otherwise carried forward key by key.
func TestStaleAgentsReportsAppServerToggle(t *testing.T) {
	template := func(on bool) config.TemplateConfig {
		tmpl := config.TemplateConfig{Harness: "codex"}
		if on {
			tmpl.HarnessOptions = map[string]any{"app_server": true}
		}
		return tmpl
	}
	tests := []struct {
		name    string
		layered bool
		on      bool
		added   bool
		removed bool
	}{
		{name: "layered turned on", layered: true, on: true, added: true},
		{name: "layered turned off", layered: true, removed: true},
		{name: "legacy turned on", on: true, added: true},
		{name: "legacy turned off", removed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := staleFixture(t, template(tt.on), func(r *agentstore.Record, curArgs []string, _ map[string]string) {
				r.Harness = "codex"
				r.ClaudeArgs = curArgs
				r.EnvLayered = tt.layered
				r.Env = map[string]string{"KEEP": "v"}
				if tt.removed {
					r.Env[codexharness.AppServerEnv] = "1"
				}
			})

			stale := m.StaleAgents()
			if len(stale) != 1 {
				t.Fatalf("StaleAgents() = %+v, want the toggle reported", stale)
			}
			if got := slices.Contains(stale[0].EnvAdded, codexharness.AppServerEnv); got != tt.added {
				t.Errorf("EnvAdded = %v, contains key = %v, want %v", stale[0].EnvAdded, got, tt.added)
			}
			if got := slices.Contains(stale[0].EnvRemoved, codexharness.AppServerEnv); got != tt.removed {
				t.Errorf("EnvRemoved = %v, contains key = %v, want %v", stale[0].EnvRemoved, got, tt.removed)
			}
		})
	}
}
