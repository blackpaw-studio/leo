package turns

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/git/gittest"
	"github.com/blackpaw-studio/leo/internal/observe"
)

const agent = "alpha"

// rig is a Service over one real repo, with fake agents, dispatches and bus.
type rig struct {
	t   *testing.T
	svc *Service
	dir string

	mu        sync.Mutex
	agents    map[string]AgentInfo
	work      []Work
	now       time.Time
	events    []string
	onPublish func(agent string)
	intercept func(ctx context.Context, c Cmd) error
	budget    time.Duration
}

func (g *rig) Lookup(name string) (AgentInfo, bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	info, ok := g.agents[name]
	return info, ok, nil
}

func (g *rig) Work() []Work {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.work)
}

func (g *rig) Publish(ev observe.Event) {
	p, ok := ev.Payload.(*observe.AgentTurnsChangedPayload)
	if !ok || ev.Type != observe.EventAgentTurnsChanged {
		g.t.Errorf("unexpected event %+v", ev)
		return
	}
	g.mu.Lock()
	g.events = append(g.events, p.Agent)
	hook := g.onPublish
	g.mu.Unlock()
	if hook != nil {
		hook(p.Agent)
	}
}

func (g *rig) published() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.events)
}

// clock advances one second per reading, so every stamp is distinct.
func (g *rig) clock() time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.now = g.now.Add(time.Second)
	return g.now
}

func (g *rig) setIntercept(fn func(ctx context.Context, c Cmd) error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.intercept = fn
}

// rigRunner is the real git with the rig's intercept in front.
type rigRunner struct {
	ExecRunner
	g *rig
}

func (r rigRunner) Run(ctx context.Context, c Cmd) ([]byte, []byte, int, error) {
	r.g.mu.Lock()
	intercept := r.g.intercept
	r.g.mu.Unlock()
	if intercept != nil {
		if err := intercept(ctx, c); err != nil {
			return nil, nil, 0, err
		}
	}
	return r.ExecRunner.Run(ctx, c)
}

func newRig(t *testing.T) *rig {
	t.Helper()
	g := &rig{t: t, dir: newRepo(t), now: time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC), budget: time.Minute}
	g.agents = map[string]AgentInfo{agent: {Workspace: g.dir, Harness: "claude", Enabled: true}}
	g.restart()
	return g
}

// restart replaces the service with a fresh one over the same refs, as a
// daemon restart does.
func (g *rig) restart() {
	g.svc = New(Options{
		Runner: rigRunner{g: g}, Agents: g, Dispatches: g, Publisher: g,
		Now: g.clock, Budget: g.budget, FallbackBudget: time.Minute, Logf: g.t.Logf,
	})
}

func (g *rig) setEnabled(on bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	info := g.agents[agent]
	info.Enabled = on
	g.agents[agent] = info
}

func (g *rig) submit(name, prompt, key string) {
	g.svc.Observe(Event{Agent: name, Kind: "UserPromptSubmit", Prompt: prompt, Key: key})
}

// end reports an end hook and waits for its snapshot.
func (g *rig) end(name, kind string) {
	g.svc.Observe(Event{Agent: name, Kind: kind})
	g.svc.pending.Wait()
}

func (g *rig) write(name, content string) {
	g.t.Helper()
	gittest.Write(g.t, filepath.Join(g.dir, name), content)
}

// turn runs one whole turn that writes content to file.
func (g *rig) turn(prompt, file, content string) {
	g.t.Helper()
	g.submit(agent, prompt, prompt)
	g.write(file, content)
	g.end(agent, "Stop")
}

func (g *rig) history(name string) []record {
	g.t.Helper()
	return mustLoad(g.t, mustOpen(g.t, g.dir), name).turns
}

// one is the agent's only turn.
func (g *rig) one(name string) record {
	g.t.Helper()
	turns := g.history(name)
	if len(turns) != 1 {
		g.t.Fatalf("%s has %d turns, want 1", name, len(turns))
	}
	return turns[0]
}

func (g *rig) show(s *snap, file string) string {
	g.t.Helper()
	if s == nil {
		g.t.Fatal("snapshot missing")
	}
	return gittest.Run(g.t, g.dir, "show", s.commit+":"+file)
}

// failAdds makes every snapshot fail until the returned func is called.
func (g *rig) failAdds() (restore func()) {
	g.setIntercept(func(_ context.Context, c Cmd) error {
		if c.Args[0] == "add" {
			return errors.New("injected add failure")
		}
		return nil
	})
	return func() { g.setIntercept(nil) }
}

func TestTurnRecordsBaseAndEnd(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.write("a.txt", "user edit\n")
	var seen []string
	g.onPublish = func(name string) {
		refs := gittest.Run(t, g.dir, "for-each-ref", "--format=%(refname:lstrip=4)", refPrefix+name)
		seen = append(seen, strings.ReplaceAll(refs, "\n", " "))
	}

	g.submit(agent, "do\nthe thing", "k1")
	g.write("a.txt", "agent edit\n")
	g.write("new.txt", "new\n")
	g.end(agent, "Stop")

	r := g.one(agent)
	if got := g.show(r.base, "a.txt"); got != "user edit" {
		t.Errorf("base a.txt = %q, want the edit made before the turn", got)
	}
	if got := g.show(r.end, "a.txt") + "/" + g.show(r.end, "new.txt"); got != "agent edit/new" {
		t.Errorf("end = %q", got)
	}
	m := r.endMeta
	if m.Seq != 1 || m.Agent != agent || m.Outcome != OutcomeCompleted || m.Baseline != BaselinePrompt ||
		m.PromptPreview != "do the thing" || m.Shared || m.Root != g.dir || !m.EndedAt.After(m.StartedAt) {
		t.Errorf("end metadata = %+v", m)
	}
	// Each event finds its refs already written.
	if want := []string{"1/base", "1/base 1/end"}; !slices.Equal(seen, want) {
		t.Errorf("refs at each event = %q, want %q", seen, want)
	}
}

func TestTurnOutcomes(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	for _, kind := range []string{"Stop", "Interrupt", "StopFailure"} {
		g.submit(agent, kind, kind)
		g.end(agent, kind)
	}
	var got []Outcome
	for _, r := range g.history(agent) {
		got = append(got, r.endMeta.Outcome)
	}
	if want := []Outcome{OutcomeCompleted, OutcomeInterrupted, OutcomeFailed}; !slices.Equal(got, want) {
		t.Errorf("outcomes = %v, want %v", got, want)
	}
}

func TestSlowStartSnapshotFallsBackToPreviousEnd(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.turn("one", "a.txt", "one\n")
	g.budget = 300 * time.Millisecond
	g.restart()
	g.setIntercept(func(ctx context.Context, c Cmd) error {
		if c.Args[0] == "add" {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	})
	g.write("a.txt", "between turns\n")

	g.submit(agent, "two", "two")
	g.setIntercept(nil)
	g.write("b.txt", "two\n")
	g.end(agent, "Stop")

	turns := g.history(agent)
	if len(turns) != 2 {
		t.Fatalf("got %d turns, want 2", len(turns))
	}
	if turns[1].base.tree != turns[0].end.tree || turns[1].endMeta.Baseline != BaselinePreviousEnd {
		t.Errorf("base = %s (%s), want the previous end %s", turns[1].base.tree, turns[1].endMeta.Baseline, turns[0].end.tree)
	}
}

// After an undo, what is on disk is the undone turn's base, not its end.
func TestFallbackAfterUndoUsesUndoneBase(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.turn("one", "a.txt", "one\n")
	g.turn("two", "a.txt", "two\n")
	r := mustOpen(t, g.dir)
	if err := r.updateRefs(context.Background(), createRef(agent, 2, refPreundo, g.history(agent)[1].end.commit)); err != nil {
		t.Fatal(err)
	}
	g.write("a.txt", "one\n")
	restore := g.failAdds()

	g.submit(agent, "three", "three")
	restore()

	turns := g.history(agent)
	if len(turns) != 3 || turns[2].base.tree != turns[1].base.tree {
		t.Fatalf("turns = %+v, want turn 3 based on turn 2's base", turns)
	}
	if !slices.Equal(turns[2].baseMeta.Expired, []int{2}) {
		t.Errorf("expired = %v, want [2]", turns[2].baseMeta.Expired)
	}
}

func TestFailedStartWithoutPreviousTurnIsNotRecorded(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	restore := g.failAdds()
	g.submit(agent, "one", "one")
	restore()
	g.end(agent, "Stop")

	if turns := g.history(agent); len(turns) != 0 {
		t.Errorf("turns = %+v, want none", turns)
	}
	if ev := g.published(); len(ev) != 0 {
		t.Errorf("events = %v, want none", ev)
	}
}

func TestMidTurnSubmitsAreIgnored(t *testing.T) {
	t.Parallel()
	for name, ev := range map[string]Event{
		"queued prompt":     {Prompt: "also this", Key: "k1"},
		"no key":            {Prompt: "also this"},
		"task notification": {Prompt: "<task-notification>done</task-notification>", Key: "k2"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newRig(t)
			g.submit(agent, "one", "k1")
			g.write("a.txt", "x\n")
			ev.Agent, ev.Kind = agent, "UserPromptSubmit"
			g.svc.Observe(ev)
			g.end(agent, "Stop")

			if r := g.one(agent); r.endMeta.Outcome != OutcomeCompleted || g.show(r.base, "a.txt") != "a" {
				t.Errorf("turn = %+v, want one turn from the first prompt", r.endMeta)
			}
		})
	}
}

func TestStrayEndIsIgnored(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.end(agent, "Stop")
	g.turn("one", "a.txt", "one\n")
	end := g.one(agent).end.commit
	g.write("a.txt", "later\n")
	g.end(agent, "Stop")

	if got := g.one(agent).end.commit; got != end {
		t.Errorf("a repeated Stop moved the end from %s to %s", end, got)
	}
}

func TestLostEndIsClosedByTheNextTurn(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.submit(agent, "one", "k1")
	g.write("a.txt", "one\n")

	g.submit(agent, "two", "k2")

	turns := g.history(agent)
	if len(turns) != 2 {
		t.Fatalf("got %d turns, want 2", len(turns))
	}
	if turns[0].end == nil || turns[0].end.tree != turns[1].base.tree || turns[0].endMeta.Outcome != OutcomeInterrupted {
		t.Errorf("turn 1 = %+v end %+v, want it interrupted at turn 2's start", turns[0].endMeta, turns[0].end)
	}
	if turns[1].end != nil {
		t.Error("turn 2 already has an end")
	}
}

// The end hook came but its snapshot failed: the next start closes the turn
// with the outcome the hook reported, whatever its key.
func TestFailedEndIsClosedByTheNextTurnWithItsOutcome(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.submit(agent, "one", "")
	restore := g.failAdds()
	g.end(agent, "StopFailure")
	restore()

	g.submit(agent, "two", "")

	turns := g.history(agent)
	if len(turns) != 2 || turns[0].end == nil || turns[0].endMeta.Outcome != OutcomeFailed {
		t.Fatalf("turns = %+v, want turn 1 closed as failed", turns)
	}
}

// A start waits for the last turn's end snapshot, but not past its budget: it
// then stops that snapshot, which would otherwise record the new turn's edits.
// When the new turn can't be recorded either, the last one can't be closed any
// more, by whatever comes next.
func TestStartGivesUpOnAStuckEndSnapshot(t *testing.T) {
	t.Parallel()
	stuck := func(ctx context.Context, c Cmd) error {
		if c.Args[0] == "add" {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	for name, next := range map[string]func(g *rig){
		"its end":                    func(g *rig) { g.end(agent, "Stop") },
		"its end after a restart":    func(g *rig) { g.restart(); g.end(agent, "Stop") },
		"a lost end":                 func(*rig) {},
		"a lost end and a restart":   func(g *rig) { g.restart() },
		"another unrecorded start":   func(g *rig) { defer g.failAdds()(); g.submit(agent, "again", "again") },
		"snapshots being turned off": func(g *rig) { g.setEnabled(false); g.submit(agent, "x", "x"); g.setEnabled(true) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newRig(t)
			g.turn("one", "a.txt", "one\n")
			g.submit(agent, "two", "two")
			g.write("a.txt", "two\n")
			g.setIntercept(stuck)
			g.svc.Observe(Event{Agent: agent, Kind: "Stop"})
			g.svc.mu.Lock()
			g.svc.Budget = 300 * time.Millisecond
			g.svc.mu.Unlock()
			g.submit(agent, "three", "three")
			g.setIntercept(nil)
			g.svc.pending.Wait()
			g.budget = time.Minute
			g.svc.mu.Lock()
			g.svc.Budget = time.Minute
			g.svc.mu.Unlock()

			g.write("three.txt", "from turn three\n")
			next(g)
			g.svc.pending.Wait()
			if l := g.list(); len(l.Turns) != 1 || l.Turns[0].Seq != 1 || l.Turns[0].Undoable {
				t.Errorf("turns after an unrecorded one = %+v, want only turn 1, not undoable", l.Turns)
			}
			g.turn("four", "four.txt", "four\n")

			for _, turn := range g.list().Turns {
				d, err := g.svc.Diff(context.Background(), agent, turn.Seq)
				must(t, err)
				for _, f := range d.Files {
					if f.Path == "three.txt" {
						t.Errorf("turn %q claims turn three's file", turn.PromptPreview)
					}
				}
			}
			if l := g.list(); len(l.Turns) != 2 || l.Turns[0].PromptPreview != "four" || !l.Turns[0].Undoable {
				t.Errorf("turns = %+v, want four and one", l.Turns)
			}
		})
	}
}

// The turn after an unrecorded one can't start from the last recorded end:
// the edits since then are another turn's.
func TestNoFallbackAcrossAnUnrecordedTurn(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.turn("one", "a.txt", "one\n")
	g.setIntercept(func(context.Context, Cmd) error { return errors.New("git is broken") })
	g.submit(agent, "two", "two")
	g.setIntercept(nil)
	g.write("two.txt", "two\n")
	g.end(agent, "Stop")

	restore := g.failAdds()
	g.submit(agent, "three", "three")
	restore()
	g.write("a.txt", "three\n")
	g.end(agent, "Stop")

	if n := len(g.history(agent)); n != 1 {
		t.Errorf("got %d turns, want only the first", n)
	}
}

func TestRestartMidTurn(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		next  func(g *rig)
		turns int
		want  Outcome
	}{
		"its end arrives":  {func(g *rig) { g.end(agent, "Stop") }, 1, OutcomeCompleted},
		"its end was lost": {func(g *rig) { g.submit(agent, "two", "k2") }, 2, OutcomeInterrupted},
		"it is steered":    {func(g *rig) { g.submit(agent, "more", "k1"); g.end(agent, "Stop") }, 1, OutcomeCompleted},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newRig(t)
			g.submit(agent, "one", "k1")
			g.restart()
			tc.next(g)

			turns := g.history(agent)
			if len(turns) != tc.turns {
				t.Fatalf("got %d turns, want %d", len(turns), tc.turns)
			}
			if m := turns[0].endMeta; m.Outcome != tc.want || !m.Shared {
				t.Errorf("turn 1 = %+v, want %s and shared (who else ran is unknown)", m, tc.want)
			}
		})
	}
}

func TestSharedFlag(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		during func(g *rig)
		want   bool
	}{
		"alone": {func(*rig) {}, false},
		"another agent starts": {func(g *rig) {
			g.submit("beta", "x", "b1")
			g.end("beta", "Stop")
		}, true},
		"an agent without snapshots starts": {func(g *rig) { g.submit("plain", "x", "p1") }, true},
		"an agent seen only as it stops":    {func(g *rig) { g.end("beta", "Stop") }, true},
		"another agent elsewhere":           {func(g *rig) { g.submit("elsewhere", "x", "e1") }, false},
		"a dispatch ran": {func(g *rig) {
			at := g.clock()
			g.work = []Work{{Cwd: filepath.Join(g.dir, "sub"), From: at, To: at.Add(time.Millisecond)}}
		}, true},
		"a dispatch still runs": {func(g *rig) { g.work = []Work{{Cwd: g.dir, From: g.now.Add(-time.Hour)}} }, true},
		"a dispatch ended before": {func(g *rig) {
			g.work = []Work{{Cwd: g.dir, From: g.now.Add(-2 * time.Hour), To: g.now.Add(-time.Hour)}}
		}, false},
		"a dispatch in its own worktree": {func(g *rig) {
			linked := filepath.Join(g.t.TempDir(), "linked")
			gittest.Run(g.t, g.dir, "worktree", "add", "-q", linked)
			g.work = []Work{{Cwd: linked, From: g.now}}
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newRig(t)
			if err := os.Mkdir(filepath.Join(g.dir, "sub"), 0o750); err != nil {
				t.Fatal(err)
			}
			g.agents["beta"] = AgentInfo{Workspace: filepath.Join(g.dir, "sub"), Harness: "codex", Enabled: true}
			g.agents["plain"] = AgentInfo{Workspace: g.dir, Harness: "pi"}
			g.agents["elsewhere"] = AgentInfo{Workspace: newRepo(t), Harness: "claude", Enabled: true}

			g.submit(agent, "one", "k1")
			tc.during(g)
			g.end(agent, "Stop")

			if got := g.one(agent).endMeta.Shared; got != tc.want {
				t.Errorf("shared = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSharedWithAgentAlreadyWorking(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.agents["beta"] = g.agents[agent]
	g.submit("beta", "long", "b1")
	g.turn("one", "a.txt", "one\n")
	if !g.one(agent).endMeta.Shared {
		t.Error("a turn beside a working agent isn't shared")
	}
	g.svc.AgentGone("beta")
	g.turn("two", "a.txt", "two\n")
	if g.history(agent)[1].endMeta.Shared {
		t.Error("a turn after the other agent is gone is shared")
	}
}

func TestUnsupportedAgentsWriteNoRefs(t *testing.T) {
	t.Parallel()
	for name, info := range map[string]AgentInfo{
		"disabled": {Harness: "claude"},
		"pi":       {Harness: "pi", Enabled: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newRig(t)
			info.Workspace = g.dir
			g.agents[agent] = info
			g.turn("one", "a.txt", "one\n")
			if refs := gittest.Run(t, g.dir, "for-each-ref", "refs/leo"); refs != "" {
				t.Errorf("refs = %s, want none", refs)
			}
		})
	}
}

func TestEndPrunesOldTurns(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	r := mustOpen(t, g.dir)
	writeTurns(t, r, agent, upTo(maxTurns)...)
	g.turn("eleven", "a.txt", "x\n")
	turns := g.history(agent)
	if len(turns) != maxTurns || turns[0].seq != 2 {
		t.Errorf("kept %d turns from %d, want 10 from 2", len(turns), turns[0].seq)
	}
}

func TestCloseWaitsForPendingEnds(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.submit(agent, "one", "k1")
	g.svc.Observe(Event{Agent: agent, Kind: "Stop"})
	g.svc.Close(context.Background())
	if g.one(agent).end == nil {
		t.Error("Close returned before the end snapshot was written")
	}
	g.submit(agent, "two", "k2")
	if n := len(g.history(agent)); n != 1 {
		t.Errorf("a closed service recorded a turn (%d)", n)
	}
}

func TestConcurrentRetriesStartOneTurn(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() { g.submit(agent, "one", "") })
	}
	wg.Wait()
	if got := fmt.Sprint(len(g.history(agent)), g.published()); got != "1 [alpha]" {
		t.Errorf("turns and events = %s, want one of each", got)
	}
}

func TestSemaphoreGivesUpOnlyWhenHeld(t *testing.T) {
	t.Parallel()
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	for range 50 { // select would pick either
		m := newSemaphore()
		unlock, err := m.lock(ended)
		if err != nil {
			t.Fatalf("a free semaphore: %v", err)
		}
		if _, err := m.lock(ended); !errors.Is(err, context.Canceled) {
			t.Fatalf("a held semaphore: %v", err)
		}
		unlock()
	}
}

// A work tree that never makes the budget must not cost it on every prompt.
func TestStartsStopTryingAWorkTreeThatIsTooSlow(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.agents["beta"] = g.agents[agent]
	var logs []string
	g.svc.Logf = func(format string, args ...any) {
		g.mu.Lock()
		defer g.mu.Unlock()
		logs = append(logs, fmt.Sprintf(format, args...))
	}
	adds := 0
	slow := func(_ context.Context, c Cmd) error {
		if c.Args[0] == "add" {
			g.mu.Lock()
			adds++
			g.mu.Unlock()
			return context.DeadlineExceeded
		}
		return nil
	}
	// prompt submits under name and reports how many snapshots that tried.
	prompt := func(name, key string) int {
		t.Helper()
		g.mu.Lock()
		adds = 0
		g.mu.Unlock()
		g.submit(name, key, key)
		g.svc.pending.Wait()
		g.mu.Lock()
		defer g.mu.Unlock()
		return adds
	}
	g.turn("zero", "a.txt", "zero\n")
	g.setIntercept(slow)
	for i := range maxStartFailures {
		// Whichever agent it is: the work tree is what's slow.
		if n := prompt([]string{agent, "beta"}[i%2], fmt.Sprint("slow", i)); n != 1 {
			t.Fatalf("start %d tried %d snapshots, want 1", i, n)
		}
	}
	logged := len(logs)
	for i := range 5 {
		if n := prompt("beta", fmt.Sprint("skipped", i)); n != 0 {
			t.Errorf("a start in the cooldown tried %d snapshots", n)
		}
	}
	if len(logs) != logged {
		t.Errorf("starts in the cooldown logged %q", logs[logged:])
	}
	if n := strings.Count(strings.Join(logs, "\n"), "too slow"); n != 1 {
		t.Errorf("the cooldown was logged %d times in %q, want once", n, logs)
	}

	advance := func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.now = g.now.Add(startCooldown)
	}
	advance()
	if n := prompt("beta", "retry"); n != 1 {
		t.Errorf("the first start after the cooldown tried %d snapshots, want 1", n)
	}
	if n := prompt("beta", "still slow"); n != 0 {
		t.Errorf("a failed retry was followed by %d snapshots, want another cooldown", n)
	}

	advance()
	g.setIntercept(nil)
	g.turn("fast again", "a.txt", "fast\n")
	g.setIntercept(slow)
	if n := prompt(agent, "slow once"); n != 1 {
		t.Errorf("after a success one start tried %d snapshots, want 1", n)
	}
	if n := prompt(agent, "slow twice"); n != 1 {
		t.Errorf("one failure after a success already started a cooldown")
	}
}

// In the cooldown turns still build on what the last one left.
func TestCooldownStillFallsBack(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.turn("zero", "a.txt", "zero\n")
	for i := range maxStartFailures + 1 {
		tried := false
		g.setIntercept(func(_ context.Context, c Cmd) error {
			if c.Args[0] == "add" {
				tried = true
				return context.DeadlineExceeded
			}
			return nil
		})
		g.submit(agent, "x", fmt.Sprint(i))
		g.submit(agent, "queued", fmt.Sprint(i)) // takes no snapshot, so proves nothing
		g.setIntercept(nil)
		if want := i < maxStartFailures; tried != want {
			t.Errorf("start %d tried a snapshot: %v, want %v", i, tried, want)
		}
		g.write("a.txt", fmt.Sprint(i))
		g.end(agent, "Stop")
	}
	turns := g.history(agent)
	last := turns[len(turns)-1]
	if len(turns) != maxStartFailures+2 || last.endMeta.Baseline != BaselinePreviousEnd || last.end == nil {
		t.Errorf("got %d turns, the last %+v; want every turn recorded", len(turns), last.endMeta)
	}
}
