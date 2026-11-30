package pi

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"testing"
	"testing/fstest"
	"time"

	"github.com/blackpaw-studio/leo/internal/harness"
)

const (
	fixtureSessionID = "01a22d18-a8c8-755d-a1f5-7ff33122ab0e"
	agentDir         = "/home/u/.pi/agent"
	fixtureFile      = "home/u/.pi/agent/sessions/--work-proj--/2026-11-30T15-35-20-520Z_" + fixtureSessionID + ".jsonl"
)

// secondTurn is a second assistant message after the fixture's real one,
// stamped five minutes later.
const secondTurn = `{"type":"message","id":"f00dfeed","parentId":"e2bec44e","timestamp":"2026-11-30T15:40:00.000Z","message":{"role":"assistant","content":[{"type":"text","text":"Done"}],"provider":"deepseek","model":"deepseek-pro","usage":{"input":200,"output":30,"cacheRead":1000,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"stop","timestamp":1796053200000,"responseId":"resp-2"}}` + "\n"

func sessionFS(t *testing.T, extra string) fstest.MapFS {
	t.Helper()
	data, err := os.ReadFile("testdata/session_interactive.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	return fstest.MapFS{fixtureFile: {Data: append(data, extra...)}}
}

func readUsage(t *testing.T, fsys fs.FS, id string, since time.Time) (harness.InteractiveUsage, error) {
	t.Helper()
	return newUsageReader(fsys).InteractiveUsage(context.Background(), harness.UsageRef{SessionID: id, AgentDir: agentDir}, since)
}

func TestInteractiveUsage(t *testing.T) {
	t.Run("totals a real session file and reports its model and last turn size", func(t *testing.T) {
		got, err := readUsage(t, sessionFS(t, ""), fixtureSessionID, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		u := got.Usage
		if u == nil || *u.InputTokens != 1139+3968 || *u.OutputTokens != 2 || *u.Turns != 1 || u.CostUSD == nil || *u.CostUSD != 0.000367908 {
			t.Fatalf("usage = %+v", u)
		}
		if got.Model != "deepseek-flash" || got.LastInputTokens == nil || *got.LastInputTokens != 1139+3968 {
			t.Fatalf("model=%q last=%v", got.Model, got.LastInputTokens)
		}
	})

	t.Run("a later turn adds to the session and moves the model and last turn", func(t *testing.T) {
		got, err := readUsage(t, sessionFS(t, secondTurn), fixtureSessionID, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if *got.Usage.Turns != 2 || *got.Usage.OutputTokens != 32 || *got.Usage.InputTokens != 5107+1200 {
			t.Fatalf("usage = %+v", got.Usage)
		}
		if got.Model != "deepseek-pro" || *got.LastInputTokens != 1200 {
			t.Fatalf("model=%q last=%v", got.Model, *got.LastInputTokens)
		}
	})

	t.Run("since keeps only the turns from the incarnation on", func(t *testing.T) {
		since := time.Date(2026, 11, 30, 15, 38, 0, 0, time.UTC)
		got, err := readUsage(t, sessionFS(t, secondTurn), fixtureSessionID, since)
		if err != nil {
			t.Fatal(err)
		}
		if *got.Usage.Turns != 1 || *got.Usage.OutputTokens != 30 {
			t.Fatalf("usage = %+v", got.Usage)
		}
	})

	t.Run("a session with no file yet is not-exist, and an id cannot name another path", func(t *testing.T) {
		if _, err := readUsage(t, sessionFS(t, ""), "no-such-session", time.Time{}); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("err = %v", err)
		}
		if _, err := readUsage(t, sessionFS(t, ""), "../"+fixtureSessionID, time.Time{}); err == nil || errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("the agent dir comes from the env when the ref has none", func(t *testing.T) {
		ref := harness.UsageRef{SessionID: fixtureSessionID, Env: map[string]string{"PI_CODING_AGENT_DIR": agentDir}}
		got, err := newUsageReader(sessionFS(t, "")).InteractiveUsage(context.Background(), ref, time.Time{})
		if err != nil || got.Usage == nil {
			t.Fatalf("got %+v err %v", got, err)
		}
	})
}
