package daemon

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/agent"
	"github.com/blackpaw-studio/leo/internal/config"
)

// fakeEnsureMgr is a tiny fake satisfying EnsureAgentManager, capturing calls
// for assertion instead of touching a real supervisor/agentstore.
type fakeEnsureMgr struct {
	live     map[string]bool
	wakeable map[string]bool
	stopped  map[string]bool
	started  []string
	spawned  []string
	startErr error
	spawnErr error
	// spawnName, when set, is returned as the spawned Record.Name instead of
	// the requested name — simulating a reservation collision that suffixed
	// the name (e.g. "foo" -> "foo-2").
	spawnName string
	// moved holds the refusal MovedErr reports for an agent moved away.
	moved map[string]error
	// known holds the status Known reports for an agent the manager knows
	// about without it being live or dormant (restoring, crash backoff).
	known map[string]string
}

func (f *fakeEnsureMgr) Known(name string) (string, bool) {
	status, ok := f.known[name]
	return status, ok
}

func (f *fakeEnsureMgr) MovedErr(name string) error { return f.moved[name] }

func (f *fakeEnsureMgr) Live(name string) bool     { return f.live[name] }
func (f *fakeEnsureMgr) Wakeable(name string) bool { return f.wakeable[name] }
func (f *fakeEnsureMgr) Stopped(name string) bool  { return f.stopped[name] }

func (f *fakeEnsureMgr) Start(name string) error {
	f.started = append(f.started, name)
	return f.startErr
}

func (f *fakeEnsureMgr) SpawnFromTemplate(_ context.Context, name string, _ config.TemplateConfig) (agent.Record, error) {
	f.spawned = append(f.spawned, name)
	if f.spawnErr != nil {
		return agent.Record{}, f.spawnErr
	}
	if f.spawnName != "" {
		return agent.Record{Name: f.spawnName}, nil
	}
	return agent.Record{Name: name}, nil
}

func TestEnsureRunningIsNoop(t *testing.T) {
	f := &fakeEnsureMgr{live: map[string]bool{"foo": true}}
	e := NewAgentEnsurer(f)

	if err := e.Ensure(context.Background(), EnsureSpec{Name: "foo"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(f.started) != 0 {
		t.Fatalf("expected no Start calls, got %v", f.started)
	}
	if len(f.spawned) != 0 {
		t.Fatalf("expected no Spawn calls, got %v", f.spawned)
	}
}

func TestEnsureWakeableStarts(t *testing.T) {
	f := &fakeEnsureMgr{wakeable: map[string]bool{"foo": true}}
	e := NewAgentEnsurer(f)

	if err := e.Ensure(context.Background(), EnsureSpec{Name: "foo"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(f.started) != 1 || f.started[0] != "foo" {
		t.Fatalf("expected Start(foo) once, got %v", f.started)
	}
	if len(f.spawned) != 0 {
		t.Fatalf("expected no Spawn calls, got %v", f.spawned)
	}
}

// TestEnsureStoppedNotWakeableRefuses is the load-bearing auto-wake guard on
// the persistent-task injection path: a dormant record with WakeOnMessage=
// false (Stopped=true, Wakeable=false — an operator-initiated stop) must be
// refused, never started and never respawned over.
func TestEnsureStoppedNotWakeableRefuses(t *testing.T) {
	f := &fakeEnsureMgr{stopped: map[string]bool{"foo": true}}
	e := NewAgentEnsurer(f)

	err := e.Ensure(context.Background(), EnsureSpec{Name: "foo"})
	if err == nil {
		t.Fatal("expected an error for a stopped, non-wakeable agent")
	}
	if len(f.started) != 0 {
		t.Fatalf("expected no Start calls, got %v", f.started)
	}
	if len(f.spawned) != 0 {
		t.Fatalf("expected no Spawn calls (must not respawn over a manually stopped agent), got %v", f.spawned)
	}
}

func TestEnsureMissingSpawns(t *testing.T) {
	f := &fakeEnsureMgr{}
	e := NewAgentEnsurer(f)
	tmpl := config.TemplateConfig{Model: "sonnet"}

	if err := e.Ensure(context.Background(), EnsureSpec{Name: "foo", Template: tmpl}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(f.spawned) != 1 || f.spawned[0] != "foo" {
		t.Fatalf("expected SpawnFromTemplate(foo) once, got %v", f.spawned)
	}
	if len(f.started) != 0 {
		t.Fatalf("expected no Start calls, got %v", f.started)
	}
}

func TestEnsureSpawnFailurePropagates(t *testing.T) {
	wantErr := errors.New("boom")
	f := &fakeEnsureMgr{spawnErr: wantErr}
	e := NewAgentEnsurer(f)

	err := e.Ensure(context.Background(), EnsureSpec{Name: "foo"})
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if !errors.Is(err, wantErr) {
		t.Fatalf("expected wrapped %v, got %v", wantErr, err)
	}
}

func TestEnsureSpawnNameCollisionFails(t *testing.T) {
	f := &fakeEnsureMgr{spawnName: "foo-2"}
	e := NewAgentEnsurer(f)

	err := e.Ensure(context.Background(), EnsureSpec{Name: "foo"})
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if len(f.spawned) != 1 || f.spawned[0] != "foo" {
		t.Fatalf("expected SpawnFromTemplate(foo) once, got %v", f.spawned)
	}
}

func TestEnsureStartFailurePropagates(t *testing.T) {
	wantErr := errors.New("boom")
	f := &fakeEnsureMgr{wakeable: map[string]bool{"foo": true}, startErr: wantErr}
	e := NewAgentEnsurer(f)

	err := e.Ensure(context.Background(), EnsureSpec{Name: "foo"})
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if !errors.Is(err, wantErr) {
		t.Fatalf("expected wrapped %v, got %v", wantErr, err)
	}
}

// TestEnsureRefusesMovedAgent: a persistent task never wakes or respawns an
// agent that moved to another host, even if its record still reads wakeable.
func TestEnsureRefusesMovedAgent(t *testing.T) {
	f := &fakeEnsureMgr{
		wakeable: map[string]bool{"foo": true},
		stopped:  map[string]bool{"foo": true},
		moved:    map[string]error{"foo": &agent.MovedError{Name: "foo", To: "laptop"}},
	}
	err := NewAgentEnsurer(f).Ensure(context.Background(), EnsureSpec{Name: "foo"})
	if !errors.Is(err, agent.ErrAgentMoved) {
		t.Fatalf("Ensure = %v, want ErrAgentMoved", err)
	}
	if !strings.Contains(err.Error(), "moved to laptop; task delivery refused on this host") {
		t.Fatalf("Ensure error = %q", err)
	}
	if len(f.started) != 0 || len(f.spawned) != 0 {
		t.Fatalf("started=%v spawned=%v for a moved agent", f.started, f.spawned)
	}
}

func ownerSpec(name string) EnsureSpec {
	return EnsureSpec{Name: name, Task: "promo", MustExist: true}
}

func TestEnsureMustExistLiveIsNoop(t *testing.T) {
	f := &fakeEnsureMgr{live: map[string]bool{"marketing": true}}
	if err := NewAgentEnsurer(f).Ensure(context.Background(), ownerSpec("marketing")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(f.started)+len(f.spawned) != 0 {
		t.Fatalf("started=%v spawned=%v, want none", f.started, f.spawned)
	}
}

func TestEnsureMustExistWakeableStarts(t *testing.T) {
	f := &fakeEnsureMgr{stopped: map[string]bool{"marketing": true}, wakeable: map[string]bool{"marketing": true}}
	if err := NewAgentEnsurer(f).Ensure(context.Background(), ownerSpec("marketing")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(f.started) != 1 || f.started[0] != "marketing" || len(f.spawned) != 0 {
		t.Fatalf("started=%v spawned=%v, want Start(marketing) only", f.started, f.spawned)
	}
}

// An owner target resumes an operator-stopped agent too: the task names the
// agent explicitly, unlike template targets, which refuse that case.
func TestEnsureMustExistOperatorStoppedStarts(t *testing.T) {
	f := &fakeEnsureMgr{stopped: map[string]bool{"marketing": true}}
	if err := NewAgentEnsurer(f).Ensure(context.Background(), ownerSpec("marketing")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(f.started) != 1 || f.started[0] != "marketing" || len(f.spawned) != 0 {
		t.Fatalf("started=%v spawned=%v, want Start(marketing) only", f.started, f.spawned)
	}
}

func TestEnsureMustExistMissingFailsWithoutSpawn(t *testing.T) {
	f := &fakeEnsureMgr{}
	err := NewAgentEnsurer(f).Ensure(context.Background(), ownerSpec("marketing"))
	if err == nil {
		t.Fatal("expected an error for a missing owner agent")
	}
	if want := `persistent task "promo": owner agent "marketing" does not exist`; !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q, want it to contain %q", err, want)
	}
	if len(f.spawned) != 0 || len(f.started) != 0 {
		t.Fatalf("started=%v spawned=%v, want none (never synthesize an owner)", f.started, f.spawned)
	}
}

func TestEnsureMustExistMovedRefuses(t *testing.T) {
	f := &fakeEnsureMgr{
		stopped: map[string]bool{"marketing": true},
		moved:   map[string]error{"marketing": &agent.MovedError{Name: "marketing", To: "apollo"}},
	}
	err := NewAgentEnsurer(f).Ensure(context.Background(), ownerSpec("marketing"))
	if err == nil || !strings.Contains(err.Error(), "apollo") {
		t.Fatalf("error %v, want a moved refusal naming the host", err)
	}
	if len(f.started)+len(f.spawned) != 0 {
		t.Fatalf("started=%v spawned=%v, want none", f.started, f.spawned)
	}
}

func TestEnsureMustExistStartFailurePropagates(t *testing.T) {
	boom := errors.New("boom")
	f := &fakeEnsureMgr{stopped: map[string]bool{"marketing": true}, startErr: boom}
	err := NewAgentEnsurer(f).Ensure(context.Background(), ownerSpec("marketing"))
	if !errors.Is(err, boom) {
		t.Fatalf("error %v, want it to wrap the start failure", err)
	}
	if len(f.spawned) != 0 {
		t.Fatalf("spawned=%v, want none after a failed start", f.spawned)
	}
}

// A record that exists but is neither live nor dormant (restoring after a
// restart, crash-loop backoff) is not "missing": the error says it is not
// running and carries its status, and the agent is never spawned or started.
func TestEnsureMustExistKnownButNotRunningReportsStatus(t *testing.T) {
	f := &fakeEnsureMgr{known: map[string]string{"marketing": "restarting"}}
	err := NewAgentEnsurer(f).Ensure(context.Background(), ownerSpec("marketing"))
	if err == nil {
		t.Fatal("expected an error for an owner agent that is not running")
	}
	for _, want := range []string{`"marketing"`, "not running", "restarting"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q should contain %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("error %q must not claim the agent does not exist", err)
	}
	if len(f.spawned)+len(f.started) != 0 {
		t.Fatalf("started=%v spawned=%v, want none", f.started, f.spawned)
	}
}
