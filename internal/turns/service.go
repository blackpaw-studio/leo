package turns

import (
	"context"
	"log"
	"slices"
	"sync"
	"time"

	"github.com/blackpaw-studio/leo/internal/observe"
)

const (
	// defaultBudget and defaultFallbackBudget bound a turn start, which the
	// harness waits for: together they stay under the 3 s `leo dispatch
	// report` gives one attempt.
	defaultBudget         = 2 * time.Second
	defaultFallbackBudget = 500 * time.Millisecond
	// maxStartFailures start snapshots of one work tree in a row running out
	// of time make the starts after them go without, for startCooldown.
	maxStartFailures = 3
	startCooldown    = 10 * time.Minute
	// operationTimeout bounds an end snapshot, an undo or a redo, inside the
	// HTTP servers' 30 s write timeout.
	operationTimeout = 25 * time.Second
	// checkReserve is the end of an undo's or redo's time kept for finding out
	// which files an interrupted one didn't restore.
	checkReserve = 5 * time.Second
)

// snapshotHarnesses report the turn hooks of a supervised agent.
var snapshotHarnesses = []string{"claude", "codex", "opencode"}

// AgentInfo is what the service needs to know about a supervised agent.
type AgentInfo struct {
	Workspace string
	Harness   string
	// Enabled is the resolved turn_snapshots setting.
	Enabled bool
}

func (a AgentInfo) unsupported() error {
	switch {
	case !slices.Contains(snapshotHarnesses, a.Harness):
		return &UnsupportedError{Reason: ReasonHarness}
	case !a.Enabled:
		return &UnsupportedError{Reason: ReasonDisabled}
	}
	return nil
}

// Agents looks supervised agents up by name, running or not.
type Agents interface {
	Lookup(name string) (info AgentInfo, found bool, err error)
}

// Work is one stretch of a dispatch working in Cwd. A zero To is still going.
type Work struct {
	Cwd      string
	From, To time.Time
}

// Dispatches lists the work of dispatches that share their caller's
// workspace; ones isolated in a worktree are left out.
type Dispatches interface {
	Work() []Work
}

// Options configure a Service. Runner, Agents and Publisher are required.
type Options struct {
	Runner     Runner
	Agents     Agents
	Dispatches Dispatches
	Publisher  observe.Publisher
	Now        func() time.Time
	// Budget bounds a turn's start snapshot, FallbackBudget what follows when
	// that fails.
	Budget, FallbackBudget time.Duration
	Logf                   func(format string, args ...any)
}

// Service records the turns of supervised agents from their hooks.
type Service struct {
	Options
	// pending counts the end snapshots being taken.
	pending sync.WaitGroup

	mu     sync.Mutex
	closed bool
	agents map[string]*agentState
	// locks serialize snapshots, undo and redo per work tree.
	locks map[string]semaphore
	// roots caches the work tree of each directory seen, for the shared flag.
	roots map[string]string
	// working maps each agent known to be mid-turn to its work tree.
	working map[string]string
	// slowStarts tracks work trees whose start snapshots run out of time.
	slowStarts map[string]slowStart
	// countCache holds finished turns' diff counts by their two commits.
	countCache map[[2]string]diffCounts
	limits     diffLimits
}

// agentState is what the service holds in memory for one agent; the turns
// themselves are in refs. Its fields are guarded by Service.mu.
type agentState struct {
	// starting admits one turn start at a time.
	starting semaphore
	// loaded is set once open reflects the refs.
	loaded bool
	// open is the turn without an end snapshot, if any.
	open *openTurn
	// stopped is set when an end hook came for the open turn and its snapshot
	// isn't written yet.
	stopped *stop
	// ending is the end snapshot being taken, if any.
	ending *ending
	// unrecorded is set while a turn went unrecorded since the last recorded
	// start. Nothing before it can be closed or built upon: that would claim
	// its edits for another turn.
	unrecorded bool
}

// slowStart counts one work tree's timed-out start snapshots since the last
// one that made it, and says when to try again once they are too many.
type slowStart struct {
	failures int
	retryAt  time.Time
}

type openTurn struct {
	seq    int
	key    string
	root   string
	shared bool
}

type stop struct {
	outcome Outcome
	at      time.Time
}

type ending struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// New returns a Service; unset optional Options get their defaults.
func New(o Options) *Service {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Budget == 0 {
		o.Budget = defaultBudget
	}
	if o.FallbackBudget == 0 {
		o.FallbackBudget = defaultFallbackBudget
	}
	if o.Logf == nil {
		o.Logf = log.Printf
	}
	return &Service{
		Options: o,
		agents:  map[string]*agentState{},
		locks:   map[string]semaphore{},
		roots:   map[string]string{},
		working: map[string]string{},

		slowStarts: map[string]slowStart{},
		countCache: map[[2]string]diffCounts{},
		limits:     defaultDiffLimits,
	}
}

// Close stops taking events and waits for the end snapshots being taken;
// when ctx ends first it cancels them.
func (s *Service) Close(ctx context.Context) {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	done := make(chan struct{})
	go func() {
		s.pending.Wait()
		close(done)
	}()
	select {
	case <-done:
		return
	case <-ctx.Done():
	}
	s.mu.Lock()
	for _, st := range s.agents {
		if st.ending != nil {
			st.ending.cancel()
		}
	}
	s.mu.Unlock()
	<-done
}

// agent is name's state, created on first use. Callers hold mu.
func (s *Service) agent(name string) *agentState {
	st := s.agents[name]
	if st == nil {
		st = &agentState{starting: newSemaphore()}
		s.agents[name] = st
	}
	return st
}

// lockRoot takes the work tree's lock, giving up when ctx ends.
func (s *Service) lockRoot(ctx context.Context, root string) (unlock func(), err error) {
	s.mu.Lock()
	sem, ok := s.locks[root]
	if !ok {
		sem = newSemaphore()
		s.locks[root] = sem
	}
	s.mu.Unlock()
	return sem.lock(ctx)
}

// publish announces that agent's stored turns changed.
func (s *Service) publish(agent string) {
	s.Publisher.Publish(observe.Event{
		Type:    observe.EventAgentTurnsChanged,
		Payload: &observe.AgentTurnsChangedPayload{Agent: agent},
	})
}

// stamp is the current time as metadata stores it.
func (s *Service) stamp() time.Time { return s.Now().UTC().Truncate(time.Millisecond) }

// semaphore is a mutex whose lock can be given up on.
type semaphore chan struct{}

func newSemaphore() semaphore { return make(semaphore, 1) }

// lock takes a free semaphore even when ctx has ended: giving up means that
// somebody else held it.
func (m semaphore) lock(ctx context.Context) (unlock func(), err error) {
	unlock = func() { <-m }
	select {
	case m <- struct{}{}:
		return unlock, nil
	default:
	}
	select {
	case m <- struct{}{}:
		return unlock, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
