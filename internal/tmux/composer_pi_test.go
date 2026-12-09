package tmux

import (
	"context"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

func piCapture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/pi_" + name + ".txt")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// piEmptyComposer is the empty editor row between pi's two rules, as the
// idle fixture renders it.
const piRule = "──────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────"

func piWithComposer(t *testing.T, rows ...string) string {
	t.Helper()
	idle := piCapture(t, "idle")
	empty := piRule + "\n\n" + piRule
	if !strings.Contains(idle, empty) {
		t.Fatal("idle fixture has no empty composer")
	}
	return strings.Replace(idle, empty, piRule+"\n"+strings.Join(rows, "\n")+"\n"+piRule, 1)
}

func TestPiComposerClassifier(t *testing.T) {
	tests := []struct {
		fixture string
		want    ComposerState
	}{
		{"idle", ComposerEmpty},
		{"aborted", ComposerEmpty},
		// The sign-in error prints above a normal, empty editor.
		{"signin", ComposerEmpty},
		{"typed", ComposerDraft},
		{"busy", ComposerBusy},
		// A steering message queued while the turn runs: still busy.
		{"queued", ComposerBusy},
		// The /tree selector draws its own rules; it is no composer.
		{"tree", ComposerUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.fixture, func(t *testing.T) {
			if got := PiComposerClassifier(piCapture(t, tt.fixture)); got != tt.want {
				t.Fatalf("got %s, want %s", got, tt.want)
			}
		})
	}
	if got := PiComposerClassifier(""); got != ComposerUnknown {
		t.Fatalf("empty capture = %s", got)
	}
}

func TestPiComposerMultiLineDraft(t *testing.T) {
	if got := PiComposerClassifier(piWithComposer(t, "first line", "second line")); got != ComposerDraft {
		t.Fatalf("got %s", got)
	}
}

func TestPiComposerScrollIndicatorRulesStillFrame(t *testing.T) {
	// A draft taller than the editor shows "↑ n more" in its top rule.
	capture := strings.Replace(piWithComposer(t, "line 9", "line 10"), piRule, "─── ↑ 8 more "+piRule[:30], 1)
	if got := PiComposerClassifier(capture); got != ComposerDraft {
		t.Fatalf("got %s", got)
	}
}

func TestPiProbeClassifier(t *testing.T) {
	tests := []struct {
		name    string
		capture string
		want    InputState
	}{
		{"idle", piCapture(t, "idle"), InputEmpty},
		{"probe landed", piWithComposer(t, "."), InputHasContent},
		{"probe landed while busy", strings.Replace(piWithComposer(t, "."), piRule, "── ⠇ Working "+piRule[:30], 1), InputHasContent},
		{"typed text is not the probe", piCapture(t, "typed"), InputEmpty},
		{"tree selector", piCapture(t, "tree"), InputUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := PiProfile().Classify(tt.capture); got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

// A paste into pi's editor must be confirmable: the scope is the rows
// between pi's rules, and the chat history above never counts.
func TestComposerScopeTextReadsPisComposer(t *testing.T) {
	capture := piWithComposer(t, "You are a leo dispatch.", "Line three here.", "first MARK-d1")
	capture = strings.Replace(capture, "\n\n\n", "\n earlier prompt MARK-d1\n\n", 1)
	scope, ok := composerScopeText(capture)
	if !ok {
		t.Fatal("pi's composer was not found")
	}
	want := "You are a leo dispatch.\nLine three here.\nfirst MARK-d1"
	if scope != want {
		t.Fatalf("scope = %q, want %q", scope, want)
	}
	if isMatch, _ := composerPasteConfirmed(capture, composerConfirmNeedle("You are a leo dispatch.\nLine three here.\n\nfirst MARK-d1"), 0, 0); !isMatch {
		t.Fatal("the landed paste was not confirmed")
	}
	if scope, _ := composerScopeText(piCapture(t, "typed")); scope != "hello there" {
		t.Fatalf("typed fixture scope = %q", scope)
	}
}

// pi aborts a turn on Escape alone; a second Escape on an idle editor opens
// /tree and Ctrl-C twice exits pi, so leo sends Escape only while the pane
// reads busy.
func TestAbortPromptWithSendsEscapeOnlyWhenBusy(t *testing.T) {
	const resolvedPane = "%7"
	for _, tt := range []struct {
		fixture string
		want    [][]string
	}{
		{"busy", [][]string{
			{"tmux", "-L", "leo", "capture-pane", "-p", "-t", resolvedPane},
			{"tmux", "-L", "leo", "send-keys", "-t", resolvedPane, "Escape"},
		}},
		{"idle", [][]string{
			{"tmux", "-L", "leo", "capture-pane", "-p", "-t", resolvedPane},
		}},
	} {
		t.Run(tt.fixture, func(t *testing.T) {
			pane := piCapture(t, tt.fixture)
			var got [][]string
			orig := execCommand
			defer func() { execCommand = orig }()
			execCommand = func(ctx context.Context, name string, args ...string) *exec.Cmd {
				if isListPanes(args) {
					return exec.Command("printf", "%s", paneListOutput(resolvedPane))
				}
				got = append(got, append([]string{name}, args...))
				if len(args) > 2 && args[2] == "capture-pane" {
					return exec.Command("printf", "%s", pane)
				}
				return exec.Command("true")
			}
			if err := AbortPromptWith(context.Background(), "tmux", "leo-pi", []string{"Escape"}, PiComposerClassifier); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("calls:\n got %#v\nwant %#v", got, tt.want)
			}
		})
	}
}

// A claude pane with a running turn and an empty composer reads busy-empty;
// aborting it must still send the abort keys.
func TestAbortPromptWithSendsKeysWhenBusyEmpty(t *testing.T) {
	const resolvedPane = "%7"
	var got [][]string
	orig := execCommand
	defer func() { execCommand = orig }()
	execCommand = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		if isListPanes(args) {
			return exec.Command("printf", "%s", paneListOutput(resolvedPane))
		}
		got = append(got, append([]string{name}, args...))
		if len(args) > 2 && args[2] == "capture-pane" {
			return exec.Command("printf", "%s", claudeBusyEmptySteerCapture)
		}
		return exec.Command("true")
	}
	if err := AbortPromptWith(context.Background(), "tmux", "leo-x", []string{"Escape"}, ClaudeComposerClassifier); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"tmux", "-L", "leo", "capture-pane", "-p", "-t", resolvedPane},
		{"tmux", "-L", "leo", "send-keys", "-t", resolvedPane, "Escape"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("calls:\n got %#v\nwant %#v", got, want)
	}
}
