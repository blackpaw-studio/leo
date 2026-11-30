package tmux

import (
	"os"
	"strings"
	"testing"
)

func agyCapture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/antigravity_" + name + ".txt")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestAntigravityComposerClassifier(t *testing.T) {
	tests := []struct {
		fixture string
		want    ComposerState
	}{
		{"idle", ComposerEmpty},
		{"after_turn", ComposerEmpty},
		{"after_escape", ComposerEmpty},
		{"resumed", ComposerEmpty},
		{"ctrlc_idle", ComposerEmpty},
		{"typed", ComposerDraft},
		{"busy", ComposerBusy},
		{"busy_tool", ComposerBusy},
		{"permission", ComposerUnknown},
		{"trust", ComposerUnknown},
		{"onboard_theme", ComposerUnknown},
		{"onboard_tos", ComposerUnknown},
		{"signin", ComposerUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.fixture, func(t *testing.T) {
			if got := AntigravityComposerClassifier(agyCapture(t, tt.fixture)); got != tt.want {
				t.Fatalf("got %s, want %s", got, tt.want)
			}
		})
	}
	if got := AntigravityComposerClassifier(""); got != ComposerUnknown {
		t.Fatalf("empty capture = %s", got)
	}
}

func TestAntigravityComposerMultiLineDraft(t *testing.T) {
	idle := agyCapture(t, "idle")
	// Replace the empty composer row with a two-row draft.
	draft := strings.Replace(idle, "\n>\n", "\n> first line\n  second line\n", 1)
	if draft == idle {
		t.Fatal("fixture has no bare composer row")
	}
	if got := AntigravityComposerClassifier(draft); got != ComposerDraft {
		t.Fatalf("got %s", got)
	}
}

func TestAntigravityProbeClassifier(t *testing.T) {
	idle := agyCapture(t, "idle")
	probed := strings.Replace(idle, "\n>\n", "\n> .\n", 1)
	tests := []struct {
		name    string
		capture string
		want    InputState
	}{
		{"idle", idle, InputEmpty},
		{"probe landed", probed, InputHasContent},
		{"history line equal to probe is not the composer", strings.Replace(idle, "> /private", "> .\n> /private", 1), InputEmpty},
		{"permission menu", agyCapture(t, "permission"), InputUnknown},
		{"sign-in", agyCapture(t, "signin"), InputUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := AntigravityProbeClassifier(tt.capture); got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}
