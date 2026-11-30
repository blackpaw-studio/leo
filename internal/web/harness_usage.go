package web

import (
	"context"
	"fmt"
	"time"

	"github.com/blackpaw-studio/leo/internal/agent"
	"github.com/blackpaw-studio/leo/internal/harness"
	"github.com/blackpaw-studio/leo/internal/observe"
)

// harnessUsageLister lists the running agents whose harness records its own
// interactive usage (it implements harness.InteractiveUsageReader), the way
// codexUsageLister does for codex: with a live process, the supervisor's own
// start time, and the session id leo stored for the agent, if any.
type harnessUsageLister struct {
	list      func() []agent.Record
	states    func() map[string]ProcessStateInfo
	resolve   func(name string) (harnessName string, h harness.SessionHandle, ok bool)
	hasReader func(harnessName string) bool
}

// HarnessAgents implements observe.HarnessAgentLister.
func (l harnessUsageLister) HarnessAgents() []observe.HarnessAgent {
	states := l.states()
	var out []observe.HarnessAgent
	for _, rec := range l.list() {
		status, startedAt := rec.Status, rec.StartedAt
		if st, ok := states[rec.Name]; ok {
			status = st.Status
			if !st.StartedAt.IsZero() {
				startedAt = st.StartedAt
			}
		}
		if status != "running" {
			continue
		}
		harnessName, h, ok := l.resolve(rec.Name)
		if !ok || !l.hasReader(harnessName) {
			continue
		}
		a := observe.HarnessAgent{Name: rec.Name, Harness: harnessName, Workspace: h.Workspace, Env: h.Env, StartedAt: startedAt}
		if h.IDs != nil {
			a.SessionID = h.IDs.Get()
		}
		out = append(out, a)
	}
	return out
}

// usageReaderFor is the interactive usage reader of a registered harness, nil
// when it has none.
func usageReaderFor(harnessName string) harness.InteractiveUsageReader {
	h, err := harness.Get(harnessName)
	if err != nil {
		return nil
	}
	r, _ := h.(harness.InteractiveUsageReader)
	return r
}

// readHarnessUsage adapts harness readers (found by harness name) to the
// poller's reader: input and output tokens add up to the tokens it reports.
func readHarnessUsage(readerFor func(harnessName string) harness.InteractiveUsageReader) observe.HarnessReader {
	return func(ctx context.Context, a observe.HarnessAgent, since time.Time) (observe.HarnessReading, error) {
		r := readerFor(a.Harness)
		if r == nil {
			return observe.HarnessReading{}, fmt.Errorf("harness %q records no interactive usage", a.Harness)
		}
		got, err := r.InteractiveUsage(ctx, harness.UsageRef{SessionID: a.SessionID, Workspace: a.Workspace, AgentDir: a.AgentDir, Env: a.Env}, since)
		if err != nil {
			return observe.HarnessReading{}, err
		}
		return harnessReading(got), nil
	}
}

func harnessReading(got harness.InteractiveUsage) observe.HarnessReading {
	u := got.Usage
	if u == nil {
		return observe.HarnessReading{}
	}
	var tokens int64
	if u.InputTokens != nil {
		tokens += *u.InputTokens
	}
	if u.OutputTokens != nil {
		tokens += *u.OutputTokens
	}
	return observe.HarnessReading{Present: true, Tokens: tokens, CostUSD: u.CostUSD, Model: got.Model}
}

// startHarnessUsagePoller runs the daemon-wide poller of the harnesses that
// record their own interactive usage into the bridge feed until ctx ends; the
// returned channel closes once it has stopped (at once when there is nothing
// to poll).
func (s *Server) startHarnessUsagePoller(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	sink, ok := s.bridgeFeed.(observe.HarnessUsageSink)
	if !ok || s.agentSvc == nil {
		close(done)
		return done
	}
	lister := harnessUsageLister{
		list: s.agentSvc.List, states: s.processStates, resolve: s.agentSvc.ResolveHandle,
		hasReader: func(name string) bool { return usageReaderFor(name) != nil },
	}
	poller := observe.NewHarnessPoller(observe.HarnessUsageSource, lister, readHarnessUsage(usageReaderFor), sink, observe.HarnessPollerOptions{})
	go func() {
		defer close(done)
		poller.Run(ctx)
	}()
	return done
}
