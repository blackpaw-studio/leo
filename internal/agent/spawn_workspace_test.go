package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/blackpaw-studio/leo/internal/agentstore"
	"github.com/blackpaw-studio/leo/internal/config"
)

func newWorkspaceManager(t *testing.T) (*Manager, string, *capturingSupervisor) {
	t.Helper()
	home := t.TempDir()
	cfg := &config.Config{
		HomePath:  home,
		Defaults:  config.DefaultsConfig{Model: "sonnet"},
		Templates: map[string]config.TemplateConfig{"assistant": {Workspace: filepath.Join(home, "tmplws")}},
	}
	sup := &capturingSupervisor{}
	return New(func() (*config.Config, error) { return cfg, nil }, sup, "", "tok"), home, sup
}

func TestSpawnWithWorkspaceUsesAndPersistsResolvedDir(t *testing.T) {
	m, home, _ := newWorkspaceManager(t)
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(real)

	rec, err := m.Spawn(context.Background(), SpawnSpec{Template: "assistant", Workspace: link})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if rec.Workspace != want {
		t.Errorf("Workspace = %q, want resolved %q", rec.Workspace, want)
	}
	stored, err := agentstore.Load(agentstore.FilePath(home))
	if err != nil || stored[rec.Name].Workspace != want {
		t.Errorf("stored workspace = %q (err %v), want %q", stored[rec.Name].Workspace, err, want)
	}
	if _, err := os.Stat(filepath.Join(home, "tmplws")); err == nil {
		t.Error("template workspace must not be created when overridden")
	}
}

func TestSpawnWithBadWorkspaceIsTypedError(t *testing.T) {
	m, _, sup := newWorkspaceManager(t)
	file := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, ws := range map[string]string{
		"relative":   "some/dir",
		"missing":    filepath.Join(t.TempDir(), "nope"),
		"not a dir":  file,
		"dot-dot":    "../x",
		"whitespace": "  ",
	} {
		_, err := m.Spawn(context.Background(), SpawnSpec{Template: "assistant", Workspace: ws})
		var we *WorkspaceError
		if !errors.As(err, &we) || we.Code != CodeInvalidWorkspace {
			t.Errorf("%s: err = %v, want WorkspaceError %q", name, err, CodeInvalidWorkspace)
		}
	}
	if sup.spawnCall != nil {
		t.Error("nothing may be spawned for a bad workspace")
	}
}

func TestSpawnWorkspaceConflictsWithRepoAndBranch(t *testing.T) {
	m, _, _ := newWorkspaceManager(t)
	dir := t.TempDir()
	for name, spec := range map[string]SpawnSpec{
		"repo":   {Template: "assistant", Workspace: dir, Repo: "owner/repo"},
		"branch": {Template: "assistant", Workspace: dir, Repo: "owner/repo", Branch: "b"},
		"from":   {FromAgent: "x", Workspace: dir, Branch: "b"},
	} {
		_, err := m.Spawn(context.Background(), spec)
		var we *WorkspaceError
		if !errors.As(err, &we) || we.Code != CodeWorkspaceWithRepo {
			t.Errorf("%s: err = %v, want %q", name, err, CodeWorkspaceWithRepo)
		}
	}
}

// A user-supplied folder is theirs: removing the agent never touches it.
func TestDeleteNeverRemovesUserSuppliedWorkspace(t *testing.T) {
	m, home, sup := newWorkspaceManager(t)
	dir := t.TempDir()
	keep := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(keep, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	rec, err := m.Spawn(context.Background(), SpawnSpec{Template: "assistant", Workspace: dir})
	if err != nil {
		t.Fatal(err)
	}
	delete(sup.agents, rec.Name) // the process is gone
	// Make the record dormant so Delete is allowed, as after a Stop.
	stored, _ := agentstore.Load(agentstore.FilePath(home))
	r := stored[rec.Name]
	r.Stopped = true
	if err := agentstore.Save(home, r); err != nil {
		t.Fatal(err)
	}
	if err := m.Delete(context.Background(), rec.Name, DeleteOptions{Force: true, DeleteBranch: true}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if b, err := os.ReadFile(keep); err != nil || string(b) != "mine" {
		t.Errorf("workspace content gone after Delete: %v", err)
	}
}

func TestSpawnWithWorkspaceLaunchesThereAsPlainWorkspaceAgent(t *testing.T) {
	m, home, sup := newWorkspaceManager(t)
	dir := t.TempDir()
	want, _ := filepath.EvalSymlinks(dir)
	rec, err := m.Spawn(context.Background(), SpawnSpec{Template: "assistant", Workspace: dir})
	if err != nil {
		t.Fatal(err)
	}
	if sup.spawnCall == nil || sup.spawnCall.WorkDir != want {
		t.Errorf("launch WorkDir = %+v, want %q", sup.spawnCall, want)
	}
	stored, _ := agentstore.Load(agentstore.FilePath(home))
	if r := stored[rec.Name]; r.Branch != "" || r.CanonicalPath != "" {
		t.Errorf("record must not look like a worktree agent: %+v", r)
	}
}
