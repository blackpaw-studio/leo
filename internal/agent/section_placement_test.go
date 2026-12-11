package agent

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/agentstore"
	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/git"
	"github.com/blackpaw-studio/leo/internal/sidebarlayout"
)

// fakePlaceStore records the batches it is asked to place.
type fakePlaceStore struct {
	calls [][]sidebarlayout.PlaceRequest
	err   error
}

func (f *fakePlaceStore) PlaceAgents(reqs []sidebarlayout.PlaceRequest) (sidebarlayout.PlaceResult, error) {
	f.calls = append(f.calls, reqs)
	if f.err != nil {
		return sidebarlayout.PlaceResult{}, f.err
	}
	return sidebarlayout.PlaceResult{Placed: []sidebarlayout.PlacedAgent{}, CreatedSections: []string{}}, nil
}

func incidentRules() *config.AppearanceRuleList {
	return &config.AppearanceRuleList{
		{When: config.AppearanceCondition{Field: "name", Op: "contains", Value: "incident"}, Emoji: "🚨", Section: "Incident"},
	}
}

func placerFor(store SectionStore, rules *config.AppearanceRuleList, logf func(string, ...any)) SectionPlacer {
	return SectionPlacer{
		Store:  store,
		Config: func() (*config.Config, error) { return &config.Config{AppearanceRules: rules}, nil },
		Logf:   logf,
	}
}

func TestSectionPlacerPlacesAMatchingAgent(t *testing.T) {
	store := &fakePlaceStore{}
	placerFor(store, incidentRules(), nil).AgentCreated(Record{Name: "incident-db-latency", Template: "ops"})

	want := [][]sidebarlayout.PlaceRequest{{{Agent: "incident-db-latency", Section: "Incident"}}}
	if !reflect.DeepEqual(store.calls, want) {
		t.Fatalf("store calls = %+v, want %+v", store.calls, want)
	}
}

func TestSectionPlacerMakesNoStoreCallWithoutAMatchingSectionRule(t *testing.T) {
	store := &fakePlaceStore{}
	p := placerFor(store, incidentRules(), nil)

	p.AgentCreated(Record{Name: "olympus"})
	placerFor(store, nil, nil).AgentCreated(Record{Name: "incident-x"})

	if len(store.calls) != 0 {
		t.Fatalf("store calls = %+v, want none", store.calls)
	}
}

func TestSectionPlacerLogsAStoreErrorAndReturns(t *testing.T) {
	store := &fakePlaceStore{err: errors.New("disk full")}
	var logged string
	p := placerFor(store, incidentRules(), func(f string, a ...any) { logged = fmt.Sprintf(f, a...) })

	p.AgentCreated(Record{Name: "incident-x"})

	for _, want := range []string{"incident-x", "appearance_rules[0]", "Incident", "disk full"} {
		if !strings.Contains(logged, want) {
			t.Fatalf("log %q missing %q", logged, want)
		}
	}
}

func TestSectionPlacerSurvivesAConfigError(t *testing.T) {
	store := &fakePlaceStore{}
	p := SectionPlacer{Store: store, Config: func() (*config.Config, error) { return nil, errors.New("bad yaml") }}
	p.AgentCreated(Record{Name: "incident-x"}) // must not panic
	if len(store.calls) != 0 {
		t.Fatalf("store calls = %+v, want none", store.calls)
	}
}

func TestSectionPlacerAppliesUngroupedAsOneBatch(t *testing.T) {
	store := &fakePlaceStore{}
	p := placerFor(store, incidentRules(), nil)

	_, err := p.ApplyUngrouped([]Record{{Name: "incident-a"}, {Name: "olympus"}, {Name: "incident-b"}})

	if err != nil {
		t.Fatal(err)
	}
	want := [][]sidebarlayout.PlaceRequest{{{Agent: "incident-a", Section: "Incident"}, {Agent: "incident-b", Section: "Incident"}}}
	if !reflect.DeepEqual(store.calls, want) {
		t.Fatalf("store calls = %+v, want %+v", store.calls, want)
	}
}

func TestSectionPlacerAppliesNothingWithoutMatches(t *testing.T) {
	store := &fakePlaceStore{}
	res, err := placerFor(store, incidentRules(), nil).ApplyUngrouped([]Record{{Name: "olympus"}})
	if err != nil || len(store.calls) != 0 || res.Placed == nil || res.CreatedSections == nil {
		t.Fatalf("res=%+v err=%v calls=%v, want an empty non-nil result and no store call", res, err, store.calls)
	}
}

// With a real store, an agent dragged into a section before the hook runs is
// left where it is, and a later spawn joins the section the first created.
func TestSectionPlacerWithARealStore(t *testing.T) {
	store, err := sidebarlayout.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	p := placerFor(store, incidentRules(), nil)

	p.AgentCreated(Record{Name: "incident-one"})
	p.AgentCreated(Record{Name: "incident-two"})

	got := store.Get()
	if len(got.Sections) != 1 || !reflect.DeepEqual(got.Sections[0].Agents, []string{"incident-one", "incident-two"}) {
		t.Fatalf("layout = %+v, want both in one Incident section", got)
	}

	dragged, err := sidebarlayout.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dragged.Put(0, []sidebarlayout.Section{{ID: "5C1E0000-0000-4000-8000-00000000000A", Name: "Mine", Density: sidebarlayout.DensityRows, Agents: []string{"incident-x"}}}, nil); err != nil {
		t.Fatal(err)
	}
	placerFor(dragged, incidentRules(), nil).AgentCreated(Record{Name: "incident-x"})
	if got := dragged.Get(); got.Rev != 1 || len(got.Sections) != 1 {
		t.Fatalf("layout = %+v, want the dragged agent left alone", got)
	}
}

// --- Manager hook ---

type createRecorder struct{ created []Record }

func (c *createRecorder) AgentCreated(rec Record) { c.created = append(c.created, rec) }

func spawnManagerWithObserver(t *testing.T) (*Manager, *createRecorder) {
	t.Helper()
	home := t.TempDir()
	cfg := &config.Config{
		HomePath:     home,
		Defaults:     config.DefaultsConfig{Model: "sonnet"},
		Environments: map[string]config.EnvMap{"prod": {}},
		Templates:    map[string]config.TemplateConfig{"assistant": {Workspace: t.TempDir()}},
	}
	m := New(func() (*config.Config, error) { return cfg, nil }, &capturingSupervisor{}, "", "tok")
	obs := &createRecorder{}
	m.SetCreateObserver(obs)
	return m, obs
}

func TestSpawnNotifiesTheCreateObserver(t *testing.T) {
	m, obs := spawnManagerWithObserver(t)

	rec, err := m.Spawn(context.Background(), SpawnSpec{Template: "assistant", Environments: []string{"prod"}})
	if err != nil {
		t.Fatal(err)
	}

	if len(obs.created) != 1 || obs.created[0].Name != rec.Name || obs.created[0].Template != "assistant" {
		t.Fatalf("AgentCreated calls = %+v, want one for %q", obs.created, rec.Name)
	}
	if !reflect.DeepEqual(obs.created[0].Environments, []string{"prod"}) {
		t.Fatalf("observer record environments = %v, want the spawn override", obs.created[0].Environments)
	}
}

func TestSpawnFromTemplateNotifiesTheCreateObserver(t *testing.T) {
	m, obs := spawnManagerWithObserver(t)
	if _, err := m.SpawnFromTemplate(context.Background(), "nightly", config.TemplateConfig{Workspace: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if len(obs.created) != 1 || obs.created[0].Name != "nightly" {
		t.Fatalf("AgentCreated calls = %+v, want one for nightly", obs.created)
	}
}

func TestFailedSpawnDoesNotNotifyTheCreateObserver(t *testing.T) {
	home := t.TempDir()
	cfg := &config.Config{HomePath: home, Templates: map[string]config.TemplateConfig{"assistant": {Workspace: t.TempDir()}}}
	m := New(func() (*config.Config, error) { return cfg, nil }, &capturingSupervisor{spawnErr: errors.New("boom")}, "", "tok")
	obs := &createRecorder{}
	m.SetCreateObserver(obs)

	if _, err := m.Spawn(context.Background(), SpawnSpec{Template: "assistant"}); err == nil {
		t.Fatal("want a spawn error")
	}
	if len(obs.created) != 0 {
		t.Fatalf("AgentCreated calls = %+v, want none", obs.created)
	}
}

func TestSpawnWorktreeNotifiesTheCreateObserver(t *testing.T) {
	mgr, _, _ := newWorktreeTestManager(t, "leo")
	installFakeGit(t, map[string]git.BranchStatus{})
	obs := &createRecorder{}
	mgr.SetCreateObserver(obs)

	rec, err := mgr.Spawn(context.Background(), SpawnSpec{Template: "coding", Repo: "blackpaw-studio/leo", Branch: "feat/new"})
	if err != nil {
		t.Fatal(err)
	}
	if len(obs.created) != 1 || obs.created[0].Name != rec.Name {
		t.Fatalf("AgentCreated calls = %+v, want one for %q", obs.created, rec.Name)
	}
}

func TestSpawnFromAgentNotifiesTheCreateObserver(t *testing.T) {
	mgr, home, _ := newFromAgentTestManager(t)
	srcRepo := t.TempDir()
	initRemotelessRepo(t, srcRepo)
	if err := agentstore.Save(home, agentstore.Record{Name: "chronicle", Template: "claude", Workspace: srcRepo}); err != nil {
		t.Fatal(err)
	}
	obs := &createRecorder{}
	mgr.SetCreateObserver(obs)

	if _, err := mgr.Spawn(context.Background(), SpawnSpec{FromAgent: "chronicle", Branch: "a11y"}); err != nil {
		t.Fatal(err)
	}
	if len(obs.created) != 1 || obs.created[0].Name != "chronicle-a11y" {
		t.Fatalf("AgentCreated calls = %+v, want one for chronicle-a11y", obs.created)
	}
}

func TestRenameStartAndReceiveDoNotNotifyTheCreateObserver(t *testing.T) {
	home := t.TempDir()
	_ = agentstore.Save(home, agentstore.Record{Name: "leo-old", Workspace: "/w", SessionID: "sid", Stopped: true})
	_ = agentstore.Save(home, agentstore.Record{Name: "leo-stopped", Workspace: "/w", SessionID: "sid2", Stopped: true})
	m := newTestManager(t, home, &fakeSupervisor{})
	obs := &createRecorder{}
	m.SetCreateObserver(obs)
	if _, err := m.Rename("leo-old", "renamed"); err != nil {
		t.Fatal(err)
	}
	if len(obs.created) != 0 {
		t.Fatalf("Rename fired AgentCreated: %+v", obs.created)
	}
	if err := m.Start("leo-stopped"); err != nil {
		t.Fatal(err)
	}
	if len(obs.created) != 0 {
		t.Fatalf("Start fired AgentCreated: %+v", obs.created)
	}

	rm, _, _, _ := receiveManager(t)
	rm.SetCreateObserver(obs)
	if err := rm.Receive(context.Background(), ReceiveSpec{Record: arriving(t.TempDir()), From: "studio", At: receiveAt}); err != nil {
		t.Fatal(err)
	}
	if len(obs.created) != 0 {
		t.Fatalf("Receive fired AgentCreated: %+v", obs.created)
	}
}

func TestNilCreateObserverIsSafe(t *testing.T) {
	m, _ := spawnManagerWithObserver(t)
	m.SetCreateObserver(nil)
	if _, err := m.Spawn(context.Background(), SpawnSpec{Template: "assistant"}); err != nil {
		t.Fatal(err)
	}
}

func TestSectionRulesAppliesToEveryListedAgent(t *testing.T) {
	store := &fakePlaceStore{}
	rules := SectionRules{
		Placer: placerFor(store, incidentRules(), nil),
		Agents: func() []Record { return []Record{{Name: "incident-a"}, {Name: "olympus"}} },
	}
	if _, err := rules.ApplySectionRules(); err != nil {
		t.Fatal(err)
	}
	want := [][]sidebarlayout.PlaceRequest{{{Agent: "incident-a", Section: "Incident"}}}
	if !reflect.DeepEqual(store.calls, want) {
		t.Fatalf("store calls = %+v, want %+v", store.calls, want)
	}
}
