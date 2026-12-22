package service

import (
	"errors"
	"fmt"
	"io/fs"

	"github.com/blackpaw-studio/leo/internal/agentstore"
	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/observe"
	"github.com/blackpaw-studio/leo/internal/turns"
)

// turnAgents finds agents for the turn snapshot service in their stored
// records, which stopped agents keep. The setting is read from the current
// config, so an edit applies from the next turn.
type turnAgents struct {
	homePath   string
	loadConfig func() (*config.Config, error)
}

// Lookup implements turns.Agents.
func (a turnAgents) Lookup(name string) (turns.AgentInfo, bool, error) {
	records, err := agentstore.Load(agentstore.FilePath(a.homePath))
	if errors.Is(err, fs.ErrNotExist) {
		return turns.AgentInfo{}, false, nil
	}
	if err != nil {
		return turns.AgentInfo{}, false, fmt.Errorf("reading agent records: %w", err)
	}
	rec, ok := records[name]
	if !ok || rec.Moved() {
		return turns.AgentInfo{}, false, nil
	}
	cfg, err := a.loadConfig()
	if err != nil {
		return turns.AgentInfo{}, false, fmt.Errorf("loading config: %w", err)
	}
	harness := rec.Harness
	if harness == "" { // records from before the field are claude's
		harness = config.DefaultHarnessName
	}
	return turns.AgentInfo{
		Workspace: rec.Workspace,
		Harness:   harness,
		Enabled:   cfg.ResolveTurnSnapshots(cfg.Templates[rec.Template]),
	}, true, nil
}

// dispatchWork adapts the daemon's view of its dispatches, which exists only
// once the web server runs.
type dispatchWork func() []turns.Work

// Work implements turns.Dispatches.
func (f dispatchWork) Work() []turns.Work { return f() }

func newTurnsService(homePath string, loadConfig func() (*config.Config, error), work dispatchWork, publisher observe.Publisher) *turns.Service {
	return turns.New(turns.Options{
		Runner:     turns.ExecRunner{},
		Agents:     turnAgents{homePath: homePath, loadConfig: loadConfig},
		Dispatches: work,
		Publisher:  publisher,
	})
}
