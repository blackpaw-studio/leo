package tmux

import (
	"context"
	"os/exec"
	"strings"
	"testing"
)

func TestCapturePaneTargetsTheSessionsActivePaneExactly(t *testing.T) {
	orig := execCommand
	defer func() { execCommand = orig }()
	var calls [][]string
	execCommand = func(_ context.Context, _ string, args ...string) *exec.Cmd {
		calls = append(calls, args)
		return exec.Command("printf", "%s", "pane text\n")
	}
	got, err := CapturePane(context.Background(), "tmux", "leo-agy")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"-L", "leo", "capture-pane", "-p", "-t", "=leo-agy:"}
	if len(calls) != 1 || strings.Join(calls[0], "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("argv = %v, want exactly one %v", calls, want)
	}
	if got != "pane text\n" {
		t.Fatalf("capture = %q", got)
	}
}

func TestCapturePaneReportsATmuxFailure(t *testing.T) {
	orig := execCommand
	defer func() { execCommand = orig }()
	execCommand = func(context.Context, string, ...string) *exec.Cmd { return exec.Command("false") }
	if _, err := CapturePane(context.Background(), "tmux", "leo-agy"); err == nil {
		t.Fatal("a failing capture must be an error")
	}
}
