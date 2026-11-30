package observe

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"sync/atomic"
	"time"
)

// DefaultHarnessPollInterval is how often the poller reads every running
// agent's native usage record.
const DefaultHarnessPollInterval = 10 * time.Second

// HarnessUsageSource keys the generic poller's results in the sink.
const HarnessUsageSource = "interactive"

// HarnessAgent is one running agent whose harness records its own usage, as
// the poller needs it.
type HarnessAgent struct {
	Name    string
	Harness string
	// SessionID is the harness's own session id leo stored for the agent;
	// empty until the harness has told leo (such an agent has no usage yet).
	SessionID string
	Workspace string
	// AgentDir and Env are what the harness locates its record from.
	AgentDir string
	Env      map[string]string
	// StartedAt is when the agent's current process started.
	StartedAt time.Time
}

// HarnessAgentLister lists the agents worth polling: running ones only.
type HarnessAgentLister interface {
	HarnessAgents() []HarnessAgent
}

// HarnessReading is one read of a session record.
type HarnessReading struct {
	// Present is false when the record holds no usage yet.
	Present bool
	Tokens  int64
	// CostUSD is nil when the harness reports no cost.
	CostUSD *float64
	Model   string
}

// HarnessReader reads a's session record, counting entries stamped at or
// after since (the zero time counts the whole session). A record that is not
// there yet wraps fs.ErrNotExist.
type HarnessReader func(ctx context.Context, a HarnessAgent, since time.Time) (HarnessReading, error)

// HarnessPollerOptions tunes a HarnessPoller; zero values take the defaults.
type HarnessPollerOptions struct {
	Interval time.Duration
	// NewTicker replaces the wall-clock ticker (tests).
	NewTicker func(d time.Duration) (<-chan time.Time, func())
}

// HarnessPoller reads each running agent's native session record on an
// interval and hands the usage to a HarnessUsageSink under one source. A tick
// that finds the previous one still running is skipped. It never persists
// anything it reads.
type HarnessPoller struct {
	source string
	lister HarnessAgentLister
	read   HarnessReader
	sink   HarnessUsageSink
	opts   HarnessPollerOptions

	polling atomic.Bool
	// last is each agent's previous reading, kept across a read that failed;
	// only the poll holding the polling flag touches it.
	last map[string]harnessLast
}

type harnessLast struct {
	sessionID string
	usage     AgentUsage
}

// NewHarnessPoller builds a poller over lister, reading through read and
// publishing to sink under source.
func NewHarnessPoller(source string, lister HarnessAgentLister, read HarnessReader, sink HarnessUsageSink, opts HarnessPollerOptions) *HarnessPoller {
	if opts.Interval <= 0 {
		opts.Interval = DefaultHarnessPollInterval
	}
	if opts.NewTicker == nil {
		opts.NewTicker = func(d time.Duration) (<-chan time.Time, func()) {
			t := time.NewTicker(d)
			return t.C, t.Stop
		}
	}
	return &HarnessPoller{source: source, lister: lister, read: read, sink: sink, opts: opts, last: map[string]harnessLast{}}
}

// Run polls on every tick until ctx ends.
func (p *HarnessPoller) Run(ctx context.Context) {
	ticks, stop := p.opts.NewTicker(p.opts.Interval)
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			p.Tick(ctx)
		}
	}
}

// Tick polls once, returning false without publishing when the previous poll
// is still in flight or ctx ended.
func (p *HarnessPoller) Tick(ctx context.Context) bool {
	if !p.polling.CompareAndSwap(false, true) {
		return false
	}
	defer p.polling.Store(false)

	out := map[string]AgentUsage{}
	for _, a := range p.lister.HarnessAgents() {
		if ctx.Err() != nil {
			return false
		}
		if u, ok := p.poll(ctx, a); ok {
			out[a.Name] = u
		}
	}
	if ctx.Err() != nil {
		return false
	}
	p.forgetAbsent(out)
	p.sink.SetHarnessUsage(p.source, out)
	return true
}

// forgetAbsent drops the kept readings of agents the tick published nothing
// for: their usage is gone, so a later failed read must not revive it.
func (p *HarnessPoller) forgetAbsent(published map[string]AgentUsage) {
	maps.DeleteFunc(p.last, func(name string, _ harnessLast) bool {
		_, ok := published[name]
		return !ok
	})
}

// poll is a's usage this tick. ok is false when it has none: no session yet,
// nothing recorded, or an unreadable record with no earlier reading of this
// session to fall back on.
func (p *HarnessPoller) poll(ctx context.Context, a HarnessAgent) (AgentUsage, bool) {
	if a.SessionID == "" {
		return AgentUsage{}, false
	}
	session, err := p.read(ctx, a, time.Time{})
	if err != nil {
		return p.fallback(a, err)
	}
	if !session.Present {
		return AgentUsage{}, false
	}
	incarnation := session
	if !a.StartedAt.IsZero() {
		if incarnation, err = p.read(ctx, a, a.StartedAt); err != nil {
			return p.fallback(a, err)
		}
	}
	if !incarnation.Present {
		incarnation = emptyLike(session)
	}
	u := AgentUsage{
		SessionID:   a.SessionID,
		Session:     totalsOf(session),
		Incarnation: totalsOf(incarnation),
		Model:       session.Model,
	}
	p.last[a.Name] = harnessLast{sessionID: a.SessionID, usage: u}
	return u, true
}

// fallback answers a failed read: a record that is not there has no usage; any
// other failure repeats the last reading of the same session, if there is one.
func (p *HarnessPoller) fallback(a HarnessAgent, err error) (AgentUsage, bool) {
	if errors.Is(err, fs.ErrNotExist) {
		return AgentUsage{}, false
	}
	if kept, ok := p.last[a.Name]; ok && kept.sessionID == a.SessionID {
		return kept.usage, true
	}
	return AgentUsage{}, false
}

// emptyLike is a reading of nothing that reports cost the way r does.
func emptyLike(r HarnessReading) HarnessReading {
	if r.CostUSD == nil {
		return HarnessReading{}
	}
	zero := 0.0
	return HarnessReading{CostUSD: &zero}
}

func totalsOf(r HarnessReading) UsageTotals {
	t := UsageTotals{Tokens: r.Tokens, CostUnknown: r.CostUSD == nil}
	if r.CostUSD != nil {
		t.CostUSD = *r.CostUSD
	}
	return t
}
