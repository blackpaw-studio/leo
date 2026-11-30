package antigravity

import (
	"reflect"
	"testing"

	"github.com/blackpaw-studio/leo/internal/harness"
)

// agy runs a workspace's own .agents/hooks.json (and other .agents/
// customizations) whether or not the workspace is trusted, in print mode and
// for --add-dir roots too (verified 2026-11-29, agy 1.5.20), and no setting
// turns that off. A granted read would run the target repo's hooks before
// leo's guard sees a tool call, so leo refuses read grants on agy.
func TestAgyRefusesGrantedReads(t *testing.T) {
	if harness.SupportsReadOnlySandbox(Antigravity{}) {
		t.Fatal("antigravity cannot keep a target workspace's hooks from running; it must not host granted reads")
	}
}

func TestReadOnlyLaunchPlansWhateverTheModeOption(t *testing.T) {
	spec := harness.LaunchSpec{
		Kind:     harness.KindTask,
		Prompt:   "look",
		Options:  Options{Mode: "auto"},
		ReadOnly: &harness.ReadOnlySandbox{Workspaces: []string{"/srv/target"}},
	}
	got, err := (Antigravity{}).Args(spec)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--output-format", "json", "--mode", "plan", "--print=look"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("argv = %v, want %v", got, want)
	}
}

func TestEnv(t *testing.T) {
	tests := []struct {
		name string
		spec harness.LaunchSpec
		want map[string]string
	}{
		{"nothing to inject", harness.LaunchSpec{Options: Options{}}, nil},
		{"blank context", harness.LaunchSpec{Options: Options{}, SystemContext: " \n"}, nil},
		{
			"read-only and context",
			harness.LaunchSpec{
				Options:       Options{},
				SystemContext: "  You can message agents with leo_send_message.\n",
				ReadOnly:      &harness.ReadOnlySandbox{Workspaces: []string{"/srv/target"}},
			},
			map[string]string{
				"LEO_READONLY":           "1",
				"LEO_AGY_SYSTEM_CONTEXT": "You can message agents with leo_send_message.",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := (Antigravity{}).Env(tt.spec)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("env = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSessionStartReplyInjectsTheSystemContext(t *testing.T) {
	if got := string(SessionStartReply("")); got != `{}` {
		t.Fatalf("no context → pass-through, got %s", got)
	}
	got := string(SessionStartReply(`say "hi" <now>`))
	want := `{"injectSteps":[{"systemMessage":{"systemMessage":"say \"hi\" <now>"}}]}`
	if got != want {
		t.Fatalf("reply = %s, want %s", got, want)
	}
}
