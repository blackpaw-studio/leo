package observe

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"sync"
	"testing"
	"time"
)

type fakeHarnessLister struct{ agents []HarnessAgent }

func (l *fakeHarnessLister) HarnessAgents() []HarnessAgent { return l.agents }

// fakeReader answers by (session id, whether since is zero); calls records
// what it was asked.
type fakeReader struct {
	mu       sync.Mutex
	session  map[string]HarnessReading
	incarn   map[string]HarnessReading
	err      map[string]error
	sinces   []time.Time
	block    chan struct{}
	entered  chan struct{}
	callsFor map[string]int
}

func newFakeReader() *fakeReader {
	return &fakeReader{session: map[string]HarnessReading{}, incarn: map[string]HarnessReading{}, err: map[string]error{}, callsFor: map[string]int{}}
}

func (r *fakeReader) read(_ context.Context, a HarnessAgent, since time.Time) (HarnessReading, error) {
	if r.entered != nil {
		r.entered <- struct{}{}
		<-r.block
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sinces = append(r.sinces, since)
	r.callsFor[a.SessionID]++
	if err := r.err[a.SessionID]; err != nil {
		return HarnessReading{}, err
	}
	if since.IsZero() {
		return r.session[a.SessionID], nil
	}
	return r.incarn[a.SessionID], nil
}

type harnessPollerFixture struct {
	lister *fakeHarnessLister
	reader *fakeReader
	sink   *harnessSink
	poller *HarnessPoller
}

func newHarnessPollerFixture(opts HarnessPollerOptions) *harnessPollerFixture {
	f := &harnessPollerFixture{lister: &fakeHarnessLister{}, reader: newFakeReader(), sink: &harnessSink{}}
	f.poller = NewHarnessPoller("interactive", f.lister, f.reader.read, f.sink, opts)
	return f
}

func (f *harnessPollerFixture) tick(t *testing.T) map[string]AgentUsage {
	t.Helper()
	if !f.poller.Tick(context.Background()) {
		t.Fatal("tick skipped")
	}
	return f.sink.last(t)
}

func TestHarnessPoller(t *testing.T) {
	started := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	cost := 0.25

	t.Run("session reads the whole session, incarnation reads since the process start", func(t *testing.T) {
		f := newHarnessPollerFixture(HarnessPollerOptions{})
		f.lister.agents = []HarnessAgent{{Name: "pia", Harness: "pi", SessionID: "s1", StartedAt: started}}
		f.reader.session["s1"] = HarnessReading{Present: true, Tokens: 900, CostUSD: &cost, Model: "m1"}
		f.reader.incarn["s1"] = HarnessReading{Present: true, Tokens: 400, CostUSD: &cost}
		u, ok := f.tick(t)["pia"]
		if !ok || u.SessionID != "s1" || u.Session.Tokens != 900 || u.Incarnation.Tokens != 400 || u.Model != "m1" || u.Context != nil || len(u.RateLimits) != 0 {
			t.Fatalf("usage = %+v ok=%v", u, ok)
		}
		if u.Session.CostUnknown || u.Session.CostUSD != 0.25 {
			t.Fatalf("cost = %+v", u.Session)
		}
		if f.sink.sources[0] != "interactive" {
			t.Fatalf("source = %q", f.sink.sources[0])
		}
		if len(f.reader.sinces) != 2 || !f.reader.sinces[0].IsZero() || !f.reader.sinces[1].Equal(started) {
			t.Fatalf("sinces = %v", f.reader.sinces)
		}
	})

	t.Run("an incarnation with nothing recorded yet reads zero and keeps the session's cost reporting", func(t *testing.T) {
		f := newHarnessPollerFixture(HarnessPollerOptions{})
		f.lister.agents = []HarnessAgent{{Name: "pia", SessionID: "s1", StartedAt: started}}
		f.reader.session["s1"] = HarnessReading{Present: true, Tokens: 900, CostUSD: &cost}
		u := f.tick(t)["pia"]
		if u.Incarnation.Tokens != 0 || u.Incarnation.CostUnknown || u.Incarnation.CostUSD != 0 {
			t.Fatalf("incarnation = %+v", u.Incarnation)
		}
	})

	t.Run("a harness with no cost reports tokens without cost_usd", func(t *testing.T) {
		f := newHarnessPollerFixture(HarnessPollerOptions{})
		f.lister.agents = []HarnessAgent{{Name: "oc", SessionID: "s1", StartedAt: started}}
		f.reader.session["s1"] = HarnessReading{Present: true, Tokens: 10}
		f.reader.incarn["s1"] = HarnessReading{Present: true, Tokens: 10}
		raw, _ := json.Marshal(f.tick(t)["oc"].Session)
		if string(raw) != `{"tokens":10}` {
			t.Fatalf("session json = %s", raw)
		}
	})

	t.Run("an agent without a session id, or whose record is not there yet, has no usage", func(t *testing.T) {
		f := newHarnessPollerFixture(HarnessPollerOptions{})
		f.lister.agents = []HarnessAgent{{Name: "noid", StartedAt: started}, {Name: "fresh", SessionID: "s2", StartedAt: started}, {Name: "empty", SessionID: "s3", StartedAt: started}}
		f.reader.err["s2"] = fs.ErrNotExist
		got := f.tick(t) // s3 reads as nothing recorded
		if len(got) != 0 {
			t.Fatalf("usage = %+v", got)
		}
		if f.reader.callsFor[""] != 0 {
			t.Fatal("read for an agent with no session id")
		}
	})

	t.Run("a failed read keeps the last reading of the same session, never another session's", func(t *testing.T) {
		f := newHarnessPollerFixture(HarnessPollerOptions{})
		f.lister.agents = []HarnessAgent{{Name: "pia", SessionID: "s1", StartedAt: started}}
		f.reader.session["s1"] = HarnessReading{Present: true, Tokens: 900}
		f.reader.incarn["s1"] = HarnessReading{Present: true, Tokens: 900}
		f.tick(t)
		f.reader.err["s1"] = errors.New("database is locked")
		if got := f.tick(t)["pia"]; got.Session.Tokens != 900 {
			t.Fatalf("after failed read = %+v", got)
		}
		// /clear starts a new session whose record cannot be read yet.
		f.lister.agents[0].SessionID = "s9"
		f.reader.err["s9"] = errors.New("database is locked")
		if got := f.tick(t); len(got) != 0 {
			t.Fatalf("stale session usage carried to s9: %+v", got)
		}
	})

	t.Run("a new session id resets the totals to the new session", func(t *testing.T) {
		f := newHarnessPollerFixture(HarnessPollerOptions{})
		f.lister.agents = []HarnessAgent{{Name: "pia", SessionID: "s1", StartedAt: started}}
		f.reader.session["s1"] = HarnessReading{Present: true, Tokens: 900}
		f.reader.incarn["s1"] = HarnessReading{Present: true, Tokens: 900}
		f.reader.session["s2"] = HarnessReading{Present: true, Tokens: 5}
		f.reader.incarn["s2"] = HarnessReading{Present: true, Tokens: 5}
		f.tick(t)
		f.lister.agents[0].SessionID = "s2"
		if got := f.tick(t)["pia"]; got.SessionID != "s2" || got.Session.Tokens != 5 || got.Incarnation.Tokens != 5 {
			t.Fatalf("usage = %+v", got)
		}
	})

	t.Run("an agent that left the list drops out of the next result", func(t *testing.T) {
		f := newHarnessPollerFixture(HarnessPollerOptions{})
		f.lister.agents = []HarnessAgent{{Name: "pia", SessionID: "s1", StartedAt: started}}
		f.reader.session["s1"] = HarnessReading{Present: true, Tokens: 1}
		f.reader.incarn["s1"] = HarnessReading{Present: true, Tokens: 1}
		f.tick(t)
		f.lister.agents = nil
		if got := f.tick(t); len(got) != 0 {
			t.Fatalf("usage = %+v", got)
		}
	})

	t.Run("a tick that finds the last one still running is skipped", func(t *testing.T) {
		f := newHarnessPollerFixture(HarnessPollerOptions{})
		f.lister.agents = []HarnessAgent{{Name: "pia", SessionID: "s1", StartedAt: started}}
		f.reader.entered, f.reader.block = make(chan struct{}, 4), make(chan struct{})
		done := make(chan struct{})
		go func() { defer close(done); f.poller.Tick(context.Background()) }()
		<-f.reader.entered
		if f.poller.Tick(context.Background()) {
			t.Fatal("overlapping tick ran")
		}
		close(f.reader.block)
		<-done
	})

	t.Run("Run polls on each tick and stops with its context", func(t *testing.T) {
		ticks := make(chan time.Time)
		f := newHarnessPollerFixture(HarnessPollerOptions{NewTicker: func(time.Duration) (<-chan time.Time, func()) { return ticks, func() {} }})
		f.lister.agents = []HarnessAgent{{Name: "pia", SessionID: "s1", StartedAt: started}}
		f.reader.session["s1"] = HarnessReading{Present: true, Tokens: 3}
		f.reader.incarn["s1"] = HarnessReading{Present: true, Tokens: 3}
		ctx, cancel := context.WithCancel(context.Background())
		stopped := make(chan struct{})
		go func() { defer close(stopped); f.poller.Run(ctx) }()
		ticks <- time.Time{}
		ticks <- time.Time{} // accepted only once the first poll finished
		cancel()
		<-stopped
		if got := f.sink.last(t); got["pia"].Session.Tokens != 3 {
			t.Fatalf("usage = %+v", got)
		}
	})
}
