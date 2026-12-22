package service

import (
	"testing"

	"github.com/blackpaw-studio/leo/internal/agentstore"
	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/turns"
)

func TestTurnAgentsLookup(t *testing.T) {
	home := t.TempDir()
	off := false
	cfg := &config.Config{Templates: map[string]config.TemplateConfig{"quiet": {TurnSnapshots: &off}, "coder": {}}}
	agents := turnAgents{homePath: home, loadConfig: func() (*config.Config, error) { return cfg, nil }}
	if _, ok, err := agents.Lookup("any"); ok || err != nil {
		t.Errorf("lookup without records = %v, %v, want not found", ok, err)
	}
	for _, rec := range []agentstore.Record{
		{Name: "stopped", Template: "coder", Workspace: "/w", Harness: "codex", Stopped: true},
		{Name: "legacy", Template: "gone", Workspace: "/w"},
		{Name: "quiet", Template: "quiet", Workspace: "/w", Harness: "claude"},
		{Name: "moved", Template: "coder", Workspace: "/w", MovedTo: "elsewhere"},
	} {
		if err := agentstore.Save(home, rec); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]turns.AgentInfo{
		"stopped": {Workspace: "/w", Harness: "codex", Enabled: true},
		"legacy":  {Workspace: "/w", Harness: "claude", Enabled: true},
		"quiet":   {Workspace: "/w", Harness: "claude"},
	} {
		if got, ok, err := agents.Lookup(name); got != want || !ok || err != nil {
			t.Errorf("%s = %+v, %v, %v, want %+v", name, got, ok, err, want)
		}
	}
	if _, ok, _ := agents.Lookup("moved"); ok {
		t.Error("an agent moved to another host is found")
	}
}
