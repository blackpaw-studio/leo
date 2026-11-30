package web

import (
	"context"
	"errors"
	"io/fs"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/agent"
	"github.com/blackpaw-studio/leo/internal/harness"
	"github.com/blackpaw-studio/leo/internal/observe"
)

func TestHarnessUsageLister(t *testing.T) {
	procStart := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	records := []agent.Record{
		{Name: "pi-a", Status: "running", Workspace: "/ws/a", StartedAt: procStart.Add(-48 * time.Hour)},
		{Name: "pi-stopped", Status: "stopped"},
		{Name: "claude-one", Status: "running"},
		{Name: "codex-one", Status: "running"},
		{Name: "oc-noid", Status: "running", Workspace: "/ws/b", StartedAt: procStart},
	}
	handles := map[string]struct {
		harness string
		h       harness.SessionHandle
	}{
		"pi-a":       {"pi", harness.SessionHandle{Workspace: "/ws/a", Env: map[string]string{"PI_CODING_AGENT_DIR": "/pi"}, IDs: fixedIDs("sid-1")}},
		"pi-stopped": {"pi", harness.SessionHandle{}},
		"claude-one": {"claude", harness.SessionHandle{}},
		"codex-one":  {"codex", harness.SessionHandle{}},
		"oc-noid":    {"opencode", harness.SessionHandle{Workspace: "/ws/b", IDs: fixedIDs("")}},
	}
	l := harnessUsageLister{
		list: func() []agent.Record { return records },
		states: func() map[string]ProcessStateInfo {
			return map[string]ProcessStateInfo{"pi-a": {Status: "running", StartedAt: procStart}}
		},
		resolve: func(name string) (string, harness.SessionHandle, bool) {
			r, ok := handles[name]
			return r.harness, r.h, ok
		},
		// only pi and opencode record their own usage
		hasReader: func(name string) bool { return name == "pi" || name == "opencode" },
	}

	got := l.HarnessAgents()

	if len(got) != 2 {
		t.Fatalf("agents = %+v; want pi-a and oc-noid only (running, with a reader, not claude or codex)", got)
	}
	a := got[0]
	if a.Name != "pi-a" || a.Harness != "pi" || a.SessionID != "sid-1" || a.Workspace != "/ws/a" || !a.StartedAt.Equal(procStart) || a.Env["PI_CODING_AGENT_DIR"] != "/pi" {
		t.Fatalf("pi-a = %+v", a)
	}
	if got[1].Name != "oc-noid" || got[1].SessionID != "" {
		t.Fatalf("oc-noid = %+v", got[1])
	}
}

type fakeUsageReader struct {
	ref   harness.UsageRef
	since time.Time
	out   harness.InteractiveUsage
	err   error
}

func (r *fakeUsageReader) InteractiveUsage(_ context.Context, ref harness.UsageRef, since time.Time) (harness.InteractiveUsage, error) {
	r.ref, r.since = ref, since
	return r.out, r.err
}

func TestReadHarnessUsage(t *testing.T) {
	cost := 0.5
	r := &fakeUsageReader{out: harness.InteractiveUsage{
		Usage: &harness.Usage{InputTokens: harness.Int64(100), OutputTokens: harness.Int64(20), CostUSD: &cost},
		Model: "m",
	}}
	a := observe.HarnessAgent{Name: "pia", Harness: "pi", SessionID: "s1", Workspace: "/ws", AgentDir: "/d", Env: map[string]string{"K": "V"}}
	since := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	got, err := readHarnessUsage(func(string) harness.InteractiveUsageReader { return r })(context.Background(), a, since)

	if err != nil || !got.Present || got.Tokens != 120 || got.CostUSD == nil || *got.CostUSD != 0.5 || got.Model != "m" {
		t.Fatalf("got %+v err %v", got, err)
	}
	if r.ref.SessionID != "s1" || r.ref.Workspace != "/ws" || r.ref.AgentDir != "/d" || r.ref.Env["K"] != "V" || !r.since.Equal(since) {
		t.Fatalf("reader saw ref=%+v since=%v", r.ref, r.since)
	}

	r.out = harness.InteractiveUsage{}
	if got, err = readHarnessUsage(func(string) harness.InteractiveUsageReader { return r })(context.Background(), a, since); err != nil || got.Present {
		t.Fatalf("empty = %+v err %v", got, err)
	}

	r.err = fs.ErrNotExist
	if _, err = readHarnessUsage(func(string) harness.InteractiveUsageReader { return r })(context.Background(), a, since); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v", err)
	}
}
