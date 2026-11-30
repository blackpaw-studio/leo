package pi

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/harness"
	"github.com/blackpaw-studio/leo/internal/harness/tmuxtui"
	"github.com/blackpaw-studio/leo/internal/tmux"
)

func paneFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "tmux", "testdata", "pi_"+name+".txt"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type memIDs struct{ id string }

func (m *memIDs) Get() string   { return m.id }
func (m *memIDs) Set(id string) { m.id = id }
func (m *memIDs) Clear()        { m.id = "" }

func TestDriverAbortSendsEscapeOnlyWhenBusy(t *testing.T) {
	var keys []string
	var gate tmux.ComposerClassifier
	restore := tmuxtui.SetAbortPromptForTest(func(_ context.Context, _, _ string, k []string, g tmux.ComposerClassifier) error {
		keys, gate = k, g
		return nil
	})
	defer restore()
	if err := (Pi{}).Driver().(harness.TurnAborter).AbortTurn(harness.SessionHandle{TmuxSession: "leo-pi", TmuxPath: "/t/tmux"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(keys, []string{"Escape"}) {
		t.Fatalf("keys = %q, want [Escape]", keys)
	}
	if gate == nil {
		t.Fatal("abort is not gated on a busy pane")
	}
	if gate(paneFixture(t, "busy")) != tmux.ComposerBusy || gate(paneFixture(t, "idle")) == tmux.ComposerBusy {
		t.Fatal("gate does not read pi's busy and idle panes")
	}
}

func TestDriverProbesPisEditor(t *testing.T) {
	var profile tmux.Profile
	restore := tmuxtui.SetInjectPromptForTest(func(_ context.Context, _, _, _ string, p tmux.Profile) error {
		profile = p
		return nil
	})
	defer restore()
	h := harness.SessionHandle{TmuxSession: "leo-pi", TmuxPath: "/t/tmux", IDs: &memIDs{id: "s"}}
	if _, err := (Pi{}).Driver().Inject(context.Background(), h, "hi"); err != nil {
		t.Fatal(err)
	}
	if profile.Classify == nil || profile.Classify(paneFixture(t, "idle")) != tmux.InputEmpty || profile.Classify(paneFixture(t, "tree")) != tmux.InputUnknown {
		t.Fatal("inject does not probe with pi's editor classifier")
	}
}

func TestDriverDiagnosesMissingAPIKey(t *testing.T) {
	probeErr := errors.New("TUI never started accepting input")
	defer tmuxtui.SetInjectPromptForTest(func(context.Context, string, string, string, tmux.Profile) error { return probeErr })()
	defer tmuxtui.SetCapturePaneForTest(func(context.Context, string, string) (string, error) {
		return paneFixture(t, "signin"), nil
	})()
	h := harness.SessionHandle{TmuxSession: "leo-pi", TmuxPath: "/t/tmux", IDs: &memIDs{id: "s"}}
	_, err := (Pi{}).Driver().Inject(context.Background(), h, "hi")
	if !errors.Is(err, ErrNotLoggedIn) || !errors.Is(err, probeErr) {
		t.Fatalf("err = %v, want ErrNotLoggedIn wrapping the delivery error", err)
	}
}

func TestDriverLeavesOtherFailuresUndiagnosed(t *testing.T) {
	probeErr := errors.New("TUI never started accepting input")
	defer tmuxtui.SetInjectPromptForTest(func(context.Context, string, string, string, tmux.Profile) error { return probeErr })()
	defer tmuxtui.SetCapturePaneForTest(func(context.Context, string, string) (string, error) {
		return paneFixture(t, "tree"), nil
	})()
	h := harness.SessionHandle{TmuxSession: "leo-pi", TmuxPath: "/t/tmux", IDs: &memIDs{id: "s"}}
	if _, err := (Pi{}).Driver().Inject(context.Background(), h, "hi"); err != probeErr {
		t.Fatalf("err = %v, want the delivery error as is", err)
	}
}

func TestDriverRecoverQuickExit(t *testing.T) {
	d := (Pi{}).Driver().(harness.QuickExitRecovery)
	resumed := []string{"--approve", "--agent-dir", "/ov", "--session-id", "s1"}
	args, action := d.RecoverQuickExit(resumed)
	if !slices.Equal(args, []string{"--approve", "--agent-dir", "/ov"}) || action != harness.QuickExitClearAndNoResume {
		t.Fatalf("resumed: got %q, %v", args, action)
	}
	fresh := []string{"--approve", "--agent-dir", "/ov"}
	args, action = d.RecoverQuickExit(fresh)
	if !slices.Equal(args, fresh) || action != harness.QuickExitClearSession {
		t.Fatalf("fresh: got %q, %v", args, action)
	}
}

func TestDriverRefreshesSessionArgs(t *testing.T) {
	got := (Pi{}).Driver().(harness.SessionArgsRefresher).RefreshSessionArgs([]string{"--approve", "--session-id", "old"}, "new")
	if !slices.Equal(got, []string{"--approve", "--session-id", "new"}) {
		t.Fatalf("got %q", got)
	}
}

func writeSessionFile(t *testing.T, path, content string, mtime time.Time) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoverSessionIDReadsTheExtensionsRecord(t *testing.T) {
	file := filepath.Join(t.TempDir(), sessionFileName)
	h := harness.SessionHandle{Env: map[string]string{EnvSessionFile: file}}
	since := time.Now().Add(-time.Minute)

	if id, _ := discoverSessionID(context.Background(), h, since); id != "" {
		t.Fatalf("no record: id = %q", id)
	}
	writeSessionFile(t, file, "stale-id\n", since.Add(-time.Hour))
	if id, _ := discoverSessionID(context.Background(), h, since); id != "" {
		t.Fatalf("record older than since: id = %q", id)
	}
	writeSessionFile(t, file, "01a22a0f-5141-76b2-bffc-6e779e1c7e71\n", time.Now())
	if id, _ := discoverSessionID(context.Background(), h, since); id != "01a22a0f-5141-76b2-bffc-6e779e1c7e71" {
		t.Fatalf("fresh record: id = %q", id)
	}
	writeSessionFile(t, file, "--session ../x\n", time.Now())
	if id, _ := discoverSessionID(context.Background(), h, since); id != "" {
		t.Fatalf("a record that is not a plain id must be ignored, got %q", id)
	}
	if id, _ := discoverSessionID(context.Background(), harness.SessionHandle{}, since); id != "" {
		t.Fatalf("no session file in env: id = %q", id)
	}
}

// A fresh launch (reset, recreate, a restart after a cleared session) must
// not adopt the previous launch's id: the record is cleared before every
// spawn, so only this launch's session start can write it.
func TestPreLaunchClearsThePreviousLaunchsRecord(t *testing.T) {
	cache := useCacheDir(t)
	file := filepath.Join(cache, "overlays", "agent-a", sessionFileName)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	writeSessionFile(t, file, "01a22a0f-5141-76b2-bffc-6e779e1c7e71\n", time.Now())
	h := harness.SessionHandle{Env: map[string]string{EnvSessionFile: file}}
	pl, ok := (Pi{}).Driver().(harness.PreLauncher)
	if !ok {
		t.Fatal("driver has no PreLaunch")
	}
	if err := pl.PreLaunch(h); err != nil {
		t.Fatal(err)
	}
	if id, _ := discoverSessionID(context.Background(), h, time.Now().Add(-2*time.Minute)); id != "" {
		t.Fatalf("a fresh launch discovered the previous launch's id %q", id)
	}
	if err := pl.PreLaunch(h); err != nil {
		t.Fatalf("no record to clear: %v", err)
	}
}

// The env var can be overridden by template env, so PreLaunch deletes only
// a record inside leo's own overlays.
func TestPreLaunchLeavesFilesOutsideTheOverlaysAlone(t *testing.T) {
	useCacheDir(t)
	other := filepath.Join(t.TempDir(), sessionFileName)
	writeSessionFile(t, other, "keep\n", time.Now())
	h := harness.SessionHandle{Env: map[string]string{EnvSessionFile: other}}
	if err := (Pi{}).Driver().(harness.PreLauncher).PreLaunch(h); err == nil {
		t.Fatal("want an error for a record outside leo's overlays")
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("a file outside the overlays was removed: %v", err)
	}
}
