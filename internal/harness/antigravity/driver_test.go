package antigravity

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/harness"
	"github.com/blackpaw-studio/leo/internal/harness/tmuxtui"
	"github.com/blackpaw-studio/leo/internal/tmux"
)

type memIDs struct{ id string }

func (m *memIDs) Get() string   { return m.id }
func (m *memIDs) Set(id string) { m.id = id }
func (m *memIDs) Clear()        { m.id = "" }

func tmuxFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "tmux", "testdata", "antigravity_"+name+".txt"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestDriverProbesAgysComposer(t *testing.T) {
	var got tmux.Profile
	defer tmuxtui.SetInjectPromptForTest(func(_ context.Context, _, _, _ string, p tmux.Profile) error {
		got = p
		return nil
	})()
	defer tmuxtui.SetLocateTmuxForTest(func() (string, error) { return "/usr/bin/tmux", nil })()

	h := harness.SessionHandle{TmuxSession: "leo-agy", IDs: &memIDs{id: "known"}}
	if _, err := (Antigravity{}).Driver().Inject(context.Background(), h, "hi"); err != nil {
		t.Fatal(err)
	}
	if got.Classify == nil || got.Classify(tmuxFixture(t, "idle")) != tmux.InputEmpty ||
		got.Classify(tmuxFixture(t, "signin")) != tmux.InputUnknown {
		t.Fatal("driver must probe with agy's composer classifier")
	}
}

func TestDriverExplainsASignedOutOrUnfinishedAgy(t *testing.T) {
	probeErr := errors.New("never accepted input")
	defer tmuxtui.SetInjectPromptForTest(func(context.Context, string, string, string, tmux.Profile) error { return probeErr })()
	defer tmuxtui.SetLocateTmuxForTest(func() (string, error) { return "/usr/bin/tmux", nil })()

	cases := map[string]string{
		"signin":        "agy is not signed in: run `agy` once and sign in",
		"onboard_theme": "agy has not finished its first-run setup: run `agy` once and complete it",
		"onboard_tos":   "agy has not finished its first-run setup: run `agy` once and complete it",
	}
	for fixture, want := range cases {
		pane := tmuxFixture(t, fixture)
		restore := tmuxtui.SetCapturePaneForTest(func(context.Context, string, string) (string, error) { return pane, nil })
		h := harness.SessionHandle{TmuxSession: "leo-agy", IDs: &memIDs{id: "known"}}
		_, err := (Antigravity{}).Driver().Inject(context.Background(), h, "hi")
		restore()
		if err == nil || !strings.HasPrefix(err.Error(), want) || !errors.Is(err, probeErr) {
			t.Fatalf("%s: error = %v, want prefix %q wrapping the probe error", fixture, err, want)
		}
	}

	for _, fixture := range []string{"idle", "busy", "permission"} {
		pane := tmuxFixture(t, fixture)
		restore := tmuxtui.SetCapturePaneForTest(func(context.Context, string, string) (string, error) { return pane, nil })
		h := harness.SessionHandle{TmuxSession: "leo-agy", IDs: &memIDs{id: "known"}}
		_, err := (Antigravity{}).Driver().Inject(context.Background(), h, "hi")
		restore()
		if err != probeErr {
			t.Fatalf("%s: error = %v, want the probe error unchanged", fixture, err)
		}
	}
}

func TestDriverRefreshesTheConversationArg(t *testing.T) {
	d := (Antigravity{}).Driver().(harness.SessionArgsRefresher)
	got := d.RefreshSessionArgs([]string{"--model", "m", "--conversation", "old"}, "new")
	if want := []string{"--model", "m", "--conversation", "new"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("refresh = %v, want %v", got, want)
	}
}

func TestDriverRecoversAPoisonedResume(t *testing.T) {
	d := (Antigravity{}).Driver().(harness.QuickExitRecovery)
	args, action := d.RecoverQuickExit([]string{"--model", "m", "--conversation", "bad"})
	if want := []string{"--model", "m"}; !reflect.DeepEqual(args, want) || action != harness.QuickExitClearAndNoResume {
		t.Fatalf("resume quick exit = %v %v, want %v and clear+no-resume", args, action, want)
	}
	args, action = d.RecoverQuickExit([]string{"--model", "m"})
	if want := []string{"--model", "m"}; !reflect.DeepEqual(args, want) || action != harness.QuickExitClearSession {
		t.Fatalf("fresh quick exit = %v %v, want %v and clear", args, action, want)
	}
}

func TestDriverPreLaunchInstallsThePluginForThisLeo(t *testing.T) {
	calls := stubInstall(t, nil)
	prev := leoExecutableFn
	leoExecutableFn = func() (string, error) { return "/opt/leo/bin/leo", nil }
	defer func() { leoExecutableFn = prev }()

	home := t.TempDir()
	h := harness.SessionHandle{Env: map[string]string{"HOME": home}, IDs: &memIDs{}}
	if err := (Antigravity{}).Driver().(harness.PreLauncher).PreLaunch(h); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 1 || (*calls)[0].home != home {
		t.Fatalf("install calls = %+v, want one under %s", *calls, home)
	}
	hooks, err := os.ReadFile(filepath.Join(home, ".gemini", "config", "plugins", pluginName, "hooks.json"))
	if err != nil || !strings.Contains(string(hooks), "/opt/leo/bin/leo") {
		t.Fatalf("installed hooks must run this leo binary: %s %v", hooks, err)
	}
}

func TestConversationIDRoundTripsThroughTheSessionFile(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{"HOME": home, "LEO_PROCESS_NAME": "agent one"}
	before := time.Now().Add(-time.Second)
	if err := RecordConversation(env, "agent one", "cba03a9c-072f-4dbe-ab56-2f610a22af01"); err != nil {
		t.Fatal(err)
	}
	h := harness.SessionHandle{Name: "ignored", Env: env, IDs: &memIDs{}}
	id, err := discoverConversationID(context.Background(), h, before)
	if err != nil || id != "cba03a9c-072f-4dbe-ab56-2f610a22af01" {
		t.Fatalf("discover = %q, %v", id, err)
	}
}

func TestConversationDiscoveryIgnoresStaleOtherAndMalformedFiles(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{"HOME": home}
	if err := RecordConversation(env, "agy-agent", "old-id"); err != nil {
		t.Fatal(err)
	}
	if err := RecordConversation(env, "other", "other-id"); err != nil {
		t.Fatal(err)
	}
	h := harness.SessionHandle{Name: "agy-agent", Env: env, IDs: &memIDs{}}

	if id, _ := discoverConversationID(context.Background(), h, time.Now().Add(time.Minute)); id != "" {
		t.Fatalf("a file older than the launch must not count, got %q", id)
	}
	if id, _ := discoverConversationID(context.Background(), h, time.Now().Add(-time.Minute)); id != "old-id" {
		t.Fatalf("keyed by h.Name when LEO_PROCESS_NAME is unset: got %q", id)
	}
	if err := RecordConversation(env, "agy-agent", "--model evil"); err == nil {
		t.Fatal("an id that is not a plain token must be refused")
	}
	if id, _ := discoverConversationID(context.Background(), harness.SessionHandle{Name: "missing", Env: env}, time.Time{}); id != "" {
		t.Fatalf("no file → no id, got %q", id)
	}
}
