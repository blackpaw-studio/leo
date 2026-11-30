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

// A paste into agy's composer must be confirmable: the scope is the rows
// between agy's rules, glyph stripped, and the history above never counts.
func TestComposerScopeTextReadsAgysComposer(t *testing.T) {
	capture := strings.Join([]string{
		"> earlier prompt MARK-old",
		"",
		"  AGY-REPLY",
		"────────────────────────────────────────",
		"> You are a leo dispatch.",
		"  Line three here.",
		"  first MARK-d1",
		"────────────────────────────────────────",
		"                         Gemini 3.1 Pro · low",
	}, "\n")
	scope, ok := composerScopeText(capture)
	if !ok {
		t.Fatal("agy's composer was not found")
	}
	want := "You are a leo dispatch.\nLine three here.\nfirst MARK-d1"
	if scope != want {
		t.Fatalf("scope = %q, want %q", scope, want)
	}
	if isMatch, _ := composerPasteConfirmed(capture, composerConfirmNeedle("You are a leo dispatch.\nLine three here.\n\nfirst MARK-d1"), 0, 0); !isMatch {
		t.Fatal("the landed paste was not confirmed")
	}
}

// agy fires no Stop hook for an Escape, so leo reads the interruption from
// the screen: agy idle again with its "Interrupted" marker as the last
// thing above the composer.
func TestAntigravityTurnInterrupted(t *testing.T) {
	tests := []struct {
		fixture string
		want    bool
	}{
		{"after_escape", true},
		{"after_escape_tool", true},
		// Both were captured after an Escape: the last turn shown was cut.
		{"resumed", true},
		{"ctrlc_idle", true},
		{"idle", false},
		{"after_turn", false},
		{"typed", false},
		{"busy", false},
		{"busy_tool", false},
		{"permission", false},
		{"trust", false},
	}
	for _, tt := range tests {
		t.Run(tt.fixture, func(t *testing.T) {
			if got := AntigravityTurnInterrupted(agyCapture(t, tt.fixture)); got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
	// A new prompt running after the interruption is busy, not interrupted.
	busyAgain := strings.Replace(agyCapture(t, "after_escape"), "? for shortcuts", agyBusyFooter, 1)
	if AntigravityTurnInterrupted(busyAgain) {
		t.Fatal("a busy composer read as interrupted")
	}
}
