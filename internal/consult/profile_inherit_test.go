package consult

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/config"
)

// profileConfig is guardConfig plus an "alt" profile that maps explore to a
// different template than the active profile "p" does, and leaves everything
// else to fall back.
func profileConfig() *config.Config {
	cfg := guardConfig()
	cfg.Delegation.Profiles["alt"] = config.Profile{Roles: map[string]config.RoleTarget{
		"explore": {Template: "builder"},
	}}
	return cfg
}

func startUnder(t *testing.T, d *Dispatcher, req Request) (Record, error) {
	t.Helper()
	req.Prompt, req.Kind, req.Cwd = "q", "dispatch", t.TempDir()
	started, err := d.Start(context.Background(), profileConfig(), req)
	if err != nil {
		return Record{}, err
	}
	return d.Get(started.ID)
}

func mustStartUnder(t *testing.T, d *Dispatcher, req Request) Record {
	t.Helper()
	rec, err := startUnder(t, d, req)
	if err != nil {
		t.Fatalf("Start(%+v): %v", req, err)
	}
	return rec
}

func TestNestedDispatchInheritsParentRecordProfile(t *testing.T) {
	d := newNestedDispatcher(t)
	root := mustStartUnder(t, d, Request{Template: "builder", Role: "implement", Profile: "alt"})
	child := mustStartUnder(t, d, Request{Template: "builder", Role: "implement", Profile: "p", ParentDispatchID: root.ID})
	if child.Profile != "alt" {
		t.Fatalf("child profile = %q, want the parent's %q, whatever the request said", child.Profile, "alt")
	}
}

func TestExplicitTemplateParentPassesItsProfileToChildren(t *testing.T) {
	d := newNestedDispatcher(t)
	root := mustStartUnder(t, d, Request{Template: "builder", Profile: "alt"})
	child := mustStartUnder(t, d, Request{Template: "scout", ParentDispatchID: root.ID})
	grandchild := mustStartUnder(t, d, Request{Template: "scout", ParentDispatchID: child.ID})
	if child.Profile != "alt" || grandchild.Profile != "alt" {
		t.Fatalf("profiles = %q, %q; want alt at every depth", child.Profile, grandchild.Profile)
	}
}

func TestLegacyParentWithoutProfileResolvesUnderActiveProfile(t *testing.T) {
	d := newNestedDispatcher(t)
	root := mustStartUnder(t, d, Request{Template: "builder"})
	if root.Profile != "" {
		t.Fatalf("a top-level start keeps the profile it was given; got %q", root.Profile)
	}
	child := mustStartUnder(t, d, Request{Template: "scout", ParentDispatchID: root.ID})
	if child.Profile != "p" {
		t.Fatalf("child profile = %q, want the active profile %q", child.Profile, "p")
	}
}

func TestTreeProfileRefusesUnknownParent(t *testing.T) {
	d := newNestedDispatcher(t)
	_, err := d.TreeProfile("no-such-dispatch")
	var verr *ValidationError
	if !errors.As(err, &verr) || !strings.Contains(err.Error(), PolicyRefusedCode) {
		t.Fatalf("err = %v, want a policy_refused ValidationError", err)
	}
}

func TestTreeProfileReturnsRecordedProfile(t *testing.T) {
	d := newNestedDispatcher(t)
	root := mustStartUnder(t, d, Request{Template: "builder", Profile: "alt"})
	got, err := d.TreeProfile(root.ID)
	if err != nil || got != "alt" {
		t.Fatalf("TreeProfile = %q, %v", got, err)
	}
	if got, err := d.TreeProfile(""); err != nil || got != "" {
		t.Fatalf("TreeProfile(\"\") = %q, %v; a top-level caller has no parent profile", got, err)
	}
}

func TestChildOfDeletedProfileFallsBackToActiveWithWarning(t *testing.T) {
	d := newNestedDispatcher(t)
	root := mustStartUnder(t, d, Request{Template: "builder", Profile: "deleted-since"})
	child := mustStartUnder(t, d, Request{Template: "scout", ParentDispatchID: root.ID})
	if child.Profile != "p" {
		t.Fatalf("child profile = %q, want the active profile", child.Profile)
	}
	if !strings.Contains(strings.Join(child.Warnings, "\n"), "deleted-since") {
		t.Fatalf("warnings = %v, want one naming the missing profile", child.Warnings)
	}
}

// Under profile "alt", explore routes to builder, not scout: the read-only
// guard must judge the child against the inherited profile.
func TestReadOnlyGuardUsesInheritedProfile(t *testing.T) {
	d := newNestedDispatcher(t)
	root := mustStartUnder(t, d, Request{Template: "claude", Role: "plan", Profile: "alt"})
	if _, err := startUnder(t, d, Request{Template: "builder", Role: "explore", ParentDispatchID: root.ID}); err != nil {
		t.Fatalf("explore under the alt profile was refused: %v", err)
	}
	if _, err := startUnder(t, d, Request{Template: "scout", Role: "explore", ParentDispatchID: root.ID}); err == nil {
		t.Fatal("explore paired with the default profile's template was admitted under alt")
	}
}

func TestReadOnlyConsultUsesInheritedProfile(t *testing.T) {
	d := newNestedDispatcher(t)
	root := mustStartUnder(t, d, Request{Template: "claude", Role: "plan", Profile: "alt"})
	// builder is explore's template only under alt.
	_, err := d.Start(context.Background(), profileConfig(), Request{Template: "builder", Prompt: "q", Kind: "consult", Cwd: t.TempDir(), ParentDispatchID: root.ID})
	if err != nil {
		t.Fatalf("consult of the inherited profile's read-only template: %v", err)
	}
}

func TestReopenRequestKeepsProfile(t *testing.T) {
	rec := Record{ID: "abc", Template: "builder", Role: "implement", Profile: "alt", Kind: "dispatch"}
	if got := reopenRequest(rec, t.TempDir(), "again").Profile; got != "alt" {
		t.Fatalf("reopen profile = %q", got)
	}
}

func newRecordedDispatcher(t *testing.T, stateDir string) *Dispatcher {
	t.Helper()
	d := NewDispatcher(NewFileRecorder(stateDir))
	d.ExecCommandContext = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "echo", `{"type":"result","result":"ok"}`)
	}
	// Records are written as runs finish; let them settle before TempDir
	// cleanup removes the directory.
	t.Cleanup(func() {
		var ids []string
		for _, rec := range d.Records() {
			ids = append(ids, rec.ID)
		}
		d.Wait(context.Background(), ids, 5*time.Second)
	})
	return d
}

func TestProfileSurvivesDaemonRestart(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	before := newRecordedDispatcher(t, stateDir)
	parent := mustStartUnder(t, before, Request{Template: "builder", Role: "implement", Profile: "alt"})

	// A fresh dispatcher has no in-memory run for the parent: the profile can
	// only come from the persisted record.
	after := newRecordedDispatcher(t, stateDir)
	if _, ok := after.runs[parent.ID]; ok {
		t.Fatal("restarted dispatcher unexpectedly holds the parent in memory")
	}
	child := mustStartUnder(t, after, Request{Template: "scout", ParentDispatchID: parent.ID})
	if child.Profile != "alt" {
		t.Fatalf("child profile after restart = %q, want alt", child.Profile)
	}
}
