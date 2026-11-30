package consult

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/harness"
	"github.com/blackpaw-studio/leo/internal/leomcp"
)

// A headless follow-up launches the harness again, so it gets the same
// setup as the first run (agy: the leo plugin carrying the MCP server,
// system context and turn reporting).
func TestHeadlessContinuationPreparesTheHarness(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var prepared []string
	var prepErr error
	defer stubPrepareHeadless(func(h harness.Harness, _ map[string]string, leoBin string) error {
		prepared = append(prepared, h.Name()+" "+leoBin)
		return prepErr
	})()
	d := NewDispatcher(NewFileRecorder(t.TempDir()))
	d.LeoMCP = leomcp.Server{Bin: "/opt/leo/bin/leo"}
	d.ExecCommandContext = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "printf", "%s", `{"conversation_id":"c1","status":"SUCCESS","response":"ok","num_turns":1}`)
	}
	cfg := testConfig()
	started, err := d.Start(context.Background(), cfg, Request{Template: "antigravity", Prompt: "first", Cwd: t.TempDir(), Kind: "dispatch"})
	if err != nil {
		t.Fatal(err)
	}
	if first := d.Wait(context.Background(), []string{started.ID}, 5*time.Second)[0]; first.Outcome != TurnFinished {
		t.Fatalf("first = %+v", first)
	}
	sent, err := d.SendWithConfig(context.Background(), cfg, started.ID, "follow up")
	if err != nil {
		t.Fatal(err)
	}
	d.Wait(context.Background(), []string{sent.TurnID}, 5*time.Second)
	if len(prepared) != 2 || prepared[1] != "antigravity /opt/leo/bin/leo" {
		t.Fatalf("prepared = %v, want the start and the follow-up prepared", prepared)
	}

	prepErr = errors.New("agy plugin install failed")
	if _, err := d.SendWithConfig(context.Background(), cfg, started.ID, "again"); err == nil || !strings.Contains(err.Error(), "agy plugin install failed") {
		t.Fatalf("a failed setup must refuse the follow-up, got %v", err)
	}
}
