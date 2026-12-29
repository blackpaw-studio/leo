package cli

import (
	"context"
	"io"
	"reflect"
	"testing"

	"github.com/blackpaw-studio/leo/internal/codexhost"
)

func TestCodexHostPassesCodexArgvThrough(t *testing.T) {
	var got codexhost.Spec
	cmd := newCodexHostCmdWith(func(_ context.Context, spec codexhost.Spec) (int, error) {
		got = spec
		return 0, nil
	})
	// -c is also leo's --config: after "--" it is codex's.
	cmd.SetArgs([]string{"--socket", "/s.sock", "--workspace", "/w", "--",
		"/bin/codex", "resume", "abc", "-c", "k=v", "--model", "m"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	want := codexhost.Spec{Socket: "/s.sock", Workspace: "/w", Codex: "/bin/codex",
		Args: []string{"resume", "abc", "-c", "k=v", "--model", "m"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("spec = %+v, want %+v", got, want)
	}
}

func TestCodexHostExitsWithTheRunStatus(t *testing.T) {
	cmd := newCodexHostCmdWith(func(context.Context, codexhost.Spec) (int, error) { return 70, nil })
	cmd.SetArgs([]string{"--socket", "/s.sock", "--workspace", "/w", "--", "/bin/codex"})
	cmd.SetErr(io.Discard)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	err := cmd.Execute()
	if code := ExitCode(err); code != 70 {
		t.Errorf("ExitCode = %d, want 70", code)
	}
	// Nothing to add to what codex already said.
	if err == nil || err.Error() != "" {
		t.Errorf("error = %v, want one with no message", err)
	}
}

func TestCodexHostRequiresTheCommandAfterDash(t *testing.T) {
	for name, args := range map[string][]string{
		"no command":   {"--socket", "/s.sock"},
		"no separator": {"--socket", "/s.sock", "/bin/codex"},
		"no socket":    {"--", "/bin/codex"},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := newCodexHostCmdWith(func(context.Context, codexhost.Spec) (int, error) {
				t.Error("ran")
				return 0, nil
			})
			cmd.SetArgs(args)
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			if err := cmd.Execute(); err == nil {
				t.Error("Execute() = nil, want an error")
			}
		})
	}
}

func TestCodexHostIsRegisteredHidden(t *testing.T) {
	cmd, _, err := newRootCmd().Find([]string{"codex-host"})
	if err != nil || cmd.Name() != "codex-host" {
		t.Fatalf("Find(codex-host) = %v, %v", cmd.Name(), err)
	}
	if !cmd.Hidden {
		t.Error("codex-host is not hidden")
	}
}
