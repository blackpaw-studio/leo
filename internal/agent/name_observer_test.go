package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/blackpaw-studio/leo/internal/agentstore"
)

type nameObserverRecorder struct{ removed, renamed []string }

func (o *nameObserverRecorder) AgentRemoved(name string) { o.removed = append(o.removed, name) }
func (o *nameObserverRecorder) AgentRenamed(oldName, newName string) {
	o.renamed = append(o.renamed, oldName+"->"+newName)
}

func TestManagerDelete_NotifiesNameObserver(t *testing.T) {
	home := t.TempDir()
	_ = agentstore.Save(home, agentstore.Record{Name: "leo-gone", Workspace: "/w", SessionID: "sid"})
	m := newTestManager(t, home, &fakeSupervisor{})
	obs := &nameObserverRecorder{}
	m.SetNameObserver(obs)

	if err := m.Delete(context.Background(), "leo-gone", DeleteOptions{}); err != nil {
		t.Fatal(err)
	}

	if len(obs.removed) != 1 || obs.removed[0] != "leo-gone" {
		t.Fatalf("AgentRemoved calls = %v, want [leo-gone]", obs.removed)
	}
}

func TestManagerDelete_RefusedDeleteDoesNotNotifyNameObserver(t *testing.T) {
	home := t.TempDir()
	_ = agentstore.Save(home, agentstore.Record{Name: "leo-live", Workspace: "/w", SessionID: "sid"})
	sup := &fakeSupervisor{ephemeral: map[string]ProcessState{"leo-live": {Name: "leo-live", Status: "running"}}}
	m := newTestManager(t, home, sup)
	obs := &nameObserverRecorder{}
	m.SetNameObserver(obs)

	if err := m.Delete(context.Background(), "leo-live", DeleteOptions{}); !errors.Is(err, ErrAgentStillRunning) {
		t.Fatalf("err = %v, want ErrAgentStillRunning", err)
	}
	if len(obs.removed) != 0 {
		t.Fatalf("AgentRemoved calls = %v, want none", obs.removed)
	}
}

func TestManagerRename_NotifiesNameObserver(t *testing.T) {
	for name, ephemeral := range map[string]map[string]ProcessState{
		"stopped": nil,
		"running": {"leo-old": {Name: "leo-old", Status: "running"}},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			_ = agentstore.Save(home, agentstore.Record{Name: "leo-old", Workspace: "/w", SessionID: "sid", Stopped: ephemeral == nil})
			m := newTestManager(t, home, &fakeSupervisor{ephemeral: ephemeral})
			obs := &nameObserverRecorder{}
			m.SetNameObserver(obs)

			if _, err := m.Rename("leo-old", "renamed"); err != nil {
				t.Fatal(err)
			}

			if len(obs.renamed) != 1 || obs.renamed[0] != "leo-old->renamed" {
				t.Fatalf("AgentRenamed calls = %v, want [leo-old->renamed]", obs.renamed)
			}
		})
	}
}

func TestManagerRename_FailedRenameDoesNotNotifyNameObserver(t *testing.T) {
	home := t.TempDir()
	_ = agentstore.Save(home, agentstore.Record{Name: "leo-a", Workspace: "/w", SessionID: "sid", Stopped: true})
	_ = agentstore.Save(home, agentstore.Record{Name: "leo-b", Workspace: "/w", SessionID: "sid2", Stopped: true})
	m := newTestManager(t, home, &fakeSupervisor{})
	obs := &nameObserverRecorder{}
	m.SetNameObserver(obs)

	if _, err := m.Rename("leo-a", "leo-b"); err == nil {
		t.Fatal("rename onto an existing name succeeded")
	}
	if len(obs.renamed) != 0 {
		t.Fatalf("AgentRenamed calls = %v, want none", obs.renamed)
	}
}
