package service

import (
	"context"
	"testing"

	"github.com/blackpaw-studio/leo/internal/agent"
	"github.com/blackpaw-studio/leo/internal/agentstore"
	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/observe"
	"github.com/blackpaw-studio/leo/internal/sidebarlayout"
)

// Daemon boot opens the layout store under the home and hands it to the
// agent manager, so deleting an agent drops it from its section and the
// change reaches the event bus. A store that cannot open leaves the feature
// off, not the daemon down.
func TestSidebarLayoutBootWiringFollowsAgentDelete(t *testing.T) {
	home := t.TempDir()
	obs := observability{Bus: observe.NewBus()}
	obs.RunLog = observe.NewRunLog(obs.Bus, 0)
	obs.Sidebar = openSidebarLayout(home, obs.RunLog)
	if obs.Sidebar == nil {
		t.Fatal("openSidebarLayout returned no store")
	}
	events, cancelSub, _ := obs.Bus.Subscribe(16)
	defer cancelSub()

	const id = "5C1E0000-0000-4000-8000-00000000000A"
	if _, err := obs.Sidebar.Put(0, []sidebarlayout.Section{{ID: id, Name: "Pinned", Density: "rows", Agents: []string{"leo-x"}}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := agentstore.Save(home, agentstore.Record{Name: "leo-x", Workspace: "/w", SessionID: "sid", Stopped: true}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sv := NewSupervisor(ctx)
	defer stopLoops(cancel, sv)
	loader := func() (*config.Config, error) { return &config.Config{HomePath: home}, nil }
	m := agent.New(loader, sv, "", "")
	obs.wireManager(m, loader)

	if err := m.Delete(context.Background(), "leo-x", agent.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}

	if got := obs.Sidebar.Get(); got.Rev != 2 || len(got.Sections[0].Agents) != 0 {
		t.Fatalf("layout after delete = %+v, want leo-x pruned at rev 2", got)
	}
	var sawPrune bool
	for len(events) > 0 {
		ev := <-events
		if p, ok := ev.Payload.(*observe.SidebarLayoutChangedPayload); ok && p.Rev == 2 {
			sawPrune = true
		}
	}
	if !sawPrune {
		t.Fatal("the prune never reached the bus")
	}
}

func TestOpenSidebarLayoutIsNilWithoutAHome(t *testing.T) {
	if openSidebarLayout("", nil) != nil {
		t.Fatal("a store opened with no home")
	}
}

// The boot wiring's placer files a new agent into the section a rule names,
// creating it.
func TestSectionPlacerWiringPlacesANewAgent(t *testing.T) {
	home := t.TempDir()
	store := openSidebarLayout(home, nil)
	rules := config.AppearanceRuleList{{When: config.AppearanceCondition{Field: "name", Op: "contains", Value: "incident"}, Section: "Incident"}}
	loader := func() (*config.Config, error) { return &config.Config{HomePath: home, AppearanceRules: &rules}, nil }

	sectionPlacer(store, loader).AgentCreated(agent.Record{Name: "incident-db"})

	got := store.Get()
	if len(got.Sections) != 1 || got.Sections[0].Name != "Incident" || len(got.Sections[0].Agents) != 1 {
		t.Fatalf("layout = %+v, want incident-db in a new Incident section", got)
	}
}
