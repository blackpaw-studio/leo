package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/agentstore"
	"github.com/blackpaw-studio/leo/internal/bridge"
	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/harness/claude/bridgemod"
)

func bridgeDelegationConfig(enabled bool) *config.Config {
	cfg := &config.Config{Web: config.WebConfig{Enabled: true}, Delegation: &config.DelegationConfig{
		Roles:         map[string]config.RoleSpec{"implement": {UseFor: "write code"}},
		ActiveProfile: "p", Profiles: map[string]config.Profile{"p": {Roles: map[string]config.RoleTarget{"implement": {Template: "t"}}}},
	}}
	cfg.Delegation.SetEnabled(enabled)
	return cfg
}

func TestDelegationStateFromConfig(t *testing.T) {
	on := delegationStateFromConfig(bridgeDelegationConfig(true), "")
	if !on.Enabled || on.Section == "" || len(on.HideAgents) != len(config.DefaultHiddenNativeAgents) {
		t.Fatalf("on = %+v", on)
	}
	off := delegationStateFromConfig(bridgeDelegationConfig(false), "")
	if off.Enabled || off.Section != "" {
		t.Fatalf("off = %+v", off)
	}
	if got := delegationStateFromConfig(&config.Config{}, ""); got.Enabled {
		t.Fatalf("unconfigured = %+v", got)
	}
}

func TestDelegationSourceRereadsOnlyAChangedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leo.yaml")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	loads := 0
	enabled := true
	src := &delegationSource{path: path, load: func() (*config.Config, error) {
		loads++
		return bridgeDelegationConfig(enabled), nil
	}}
	first, second := src.ForAgent(""), src.ForAgent("")
	if !first.Enabled || !second.Enabled || loads != 1 {
		t.Fatalf("loads = %d, want 1 for an unchanged file", loads)
	}
	enabled = false
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	if src.ForAgent("").Enabled || loads != 2 {
		t.Fatalf("a changed file was not reread (loads %d)", loads)
	}
	src.load = func() (*config.Config, error) { loads++; return nil, errors.New("broken yaml") }
	if err := os.Chtimes(path, later.Add(time.Minute), later.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := src.ForAgent(""); got.Enabled || loads != 3 {
		t.Fatalf("a failed reload must keep the last state, got %+v (loads %d)", got, loads)
	}
}

func TestSetupConsultRuntimeServesBridgeRequestsAndPushesState(t *testing.T) {
	s, _, _ := newTestServerWithAgents(t)
	if err := config.Save(s.configPath, bridgeDelegationConfig(true)); err != nil {
		t.Fatal(err)
	}
	hub := bridge.New(bridge.Options{})
	t.Cleanup(hub.Close)
	launcher := bridgemod.NewLauncher(bridgemod.LauncherOptions{StateDir: t.TempDir(), LeoVersion: "vtest", LeoBin: "/opt/leo", Log: io.Discard})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.consultIntervals = consultLoopIntervals{bridgeState: 10 * time.Millisecond}
	s.setupConsultRuntime(Options{ParentContext: ctx, Bridge: BridgeOptions{Router: &bridge.Router{Hub: hub}, Launcher: launcher}}, nil)
	t.Cleanup(func() {
		if s.stopConsultLoop != nil {
			s.stopConsultLoop()
		}
	})

	if _, err := hub.Open("alpha", "launch-1"); err != nil {
		t.Fatal(err)
	}
	req := bridge.Report{Type: bridge.ReportRequest, Op: bridge.RequestDispatchCancel, DispatchID: "nope"}
	if err := hub.Apply("alpha", "launch-1", req); !errors.Is(err, bridge.ErrRequestDenied) {
		t.Fatalf("request: err = %v, want the dispatcher's ErrRequestDenied", err)
	}

	stream, err := hub.Connect("alpha", "launch-1")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	lineCtx, lineCancel := context.WithTimeout(ctx, 5*time.Second)
	defer lineCancel()
	line, err := stream.NextLine(lineCtx)
	if err != nil {
		t.Fatalf("no state pushed: %v", err)
	}
	var got struct {
		Op         string                 `json:"op"`
		Delegation bridge.DelegationState `json:"delegation"`
	}
	if err := json.Unmarshal(line, &got); err != nil {
		t.Fatal(err)
	}
	if got.Op != bridge.OpState || !got.Delegation.Enabled || got.Delegation.Section == "" {
		t.Fatalf("pushed %s", line)
	}
}

// profileSource builds a delegationSource over a config where template rocket
// names delegation profile "extra"; agents maps agent name to template.
func profileSource(t *testing.T, loads, agentLoads *int, agents map[string]string) *delegationSource {
	t.Helper()
	home := t.TempDir()
	path := filepath.Join(home, "leo.yaml")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{HomePath: home, Web: config.WebConfig{Enabled: true},
		Templates: map[string]config.TemplateConfig{"plain": {}, "rocket": {DelegationProfile: "extra"}},
		Delegation: &config.DelegationConfig{ActiveProfile: "p", Profiles: map[string]config.Profile{
			"p":     {Roles: map[string]config.RoleTarget{"implement": {Template: "plain"}}},
			"extra": {Roles: map[string]config.RoleTarget{"scout": {Template: "plain"}}},
		}}}
	return &delegationSource{path: path,
		load:       func() (*config.Config, error) { *loads++; return cfg, nil },
		loadAgents: func(*config.Config) map[string]string { *agentLoads++; return agents }}
}

// Two agents whose templates name different delegation profiles are told
// different role lists, from one config load and one agent-store read.
func TestDelegationSourceServesEachAgentItsTemplateProfile(t *testing.T) {
	loads, agentLoads := 0, 0
	src := profileSource(t, &loads, &agentLoads, map[string]string{"a": "plain", "b": "rocket", "c": "rocket"})
	plain, rocket := src.ForAgent("a"), src.ForAgent("b")
	if strings.Contains(plain.Section, "scout") || !strings.Contains(rocket.Section, "- scout\n") || !strings.Contains(rocket.Section, "- implement\n") {
		t.Fatalf("plain = %q\nrocket = %q", plain.Section, rocket.Section)
	}
	if again := src.ForAgent("c"); again.Section != rocket.Section || loads != 1 || agentLoads != 1 {
		t.Fatalf("agents on one profile share state; loads = %d, agent loads = %d", loads, agentLoads)
	}
	if unknown := src.ForAgent("ghost"); unknown.Section != plain.Section {
		t.Fatalf("an unknown agent gets the default profile, got %q", unknown.Section)
	}
}

// The state pusher asks once per connected key every second: the cost must not
// grow with the number of keys, nor with the number of ticks while nothing
// changed.
func TestDelegationSourceWorkIsBoundedAcrossKeysAndTicks(t *testing.T) {
	loads, agentLoads := 0, 0
	agents := map[string]string{}
	for i := range 20 {
		agents[fmt.Sprintf("agent-%d", i)] = "rocket"
	}
	src := profileSource(t, &loads, &agentLoads, agents)
	for range 5 {
		for name := range agents {
			src.ForAgent(name)
		}
	}
	if loads != 1 || agentLoads != 1 {
		t.Fatalf("100 lookups did %d config loads and %d agent-store reads; want 1 and 1", loads, agentLoads)
	}
}

func TestDelegationSourceRereadsAgentsWhenTheStoreChanges(t *testing.T) {
	loads, agentLoads := 0, 0
	src := profileSource(t, &loads, &agentLoads, map[string]string{"a": "plain"})
	src.ForAgent("a")
	store := agentstore.FilePath(filepath.Dir(src.path))
	if err := os.MkdirAll(filepath.Dir(store), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	src.ForAgent("a")
	src.ForAgent("a")
	if loads != 1 || agentLoads != 2 {
		t.Fatalf("a changed agent store: config loads = %d (want 1), agent loads = %d (want 2)", loads, agentLoads)
	}
}

// A delegation_profile set in the shared templates_file reaches bridged agents
// without leo.yaml changing.
func TestDelegationSourceFollowsTheTemplatesFile(t *testing.T) {
	home := t.TempDir()
	write := func(name, body string, mod time.Time) {
		t.Helper()
		p := filepath.Join(home, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	base := time.Now().Add(-time.Hour)
	write("leo.yaml", `templates_file: shared.yaml
web:
  enabled: true
delegation:
  active_profile: p
  profiles:
    p: {roles: {implement: rocket}}
    extra: {roles: {scout: rocket}}
`, base)
	write("shared.yaml", "templates:\n  rocket: {}\n", base)
	path := filepath.Join(home, "leo.yaml")
	src := &delegationSource{path: path, load: func() (*config.Config, error) { return config.Load(path) },
		loadAgents: func(*config.Config) map[string]string { return map[string]string{"a": "rocket"} }}
	if got := src.ForAgent("a").Section; strings.Contains(got, "scout") {
		t.Fatalf("before: %q", got)
	}
	write("shared.yaml", "templates:\n  rocket:\n    delegation_profile: extra\n", base.Add(time.Minute))
	if got := src.ForAgent("a").Section; !strings.Contains(got, "- scout\n") {
		t.Fatalf("a profile set only in templates_file was missed: %q", got)
	}
}
