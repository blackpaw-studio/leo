package codex

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestSplitArgsOption(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantServer []string
		wantTUI    []string
	}{
		{name: "empty"},
		{name: "resume", args: []string{"resume", "abc"}, wantTUI: []string{"resume", "abc"}},
		{name: "fork", args: []string{"fork", "abc"}, wantTUI: []string{"fork", "abc"}},
		{
			name:       "approval never",
			args:       []string{"-a", "never"},
			wantServer: []string{"-c", `approval_policy="never"`},
		},
		{
			name:       "sandbox",
			args:       []string{"--sandbox", "workspace-write"},
			wantServer: []string{"-c", `sandbox_mode="workspace-write"`},
		},
		{
			name:       "model",
			args:       []string{"--model", "gpt-5.6-sol"},
			wantServer: []string{"-c", `model="gpt-5.6-sol"`},
		},
		{
			name:       "config override passes through",
			args:       []string{"-c", `mcp_servers.leo.command="/bin/leo"`},
			wantServer: []string{"-c", `mcp_servers.leo.command="/bin/leo"`},
		},
		{
			name:       "resume ahead of flags",
			args:       []string{"resume", "abc", "-a", "never", "-c", "k=v"},
			wantServer: []string{"-c", `approval_policy="never"`, "-c", "k=v"},
			wantTUI:    []string{"resume", "abc"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, tui, err := SplitArgs(tt.args)
			if err != nil {
				t.Fatalf("SplitArgs() error = %v", err)
			}
			if !reflect.DeepEqual(server, tt.wantServer) {
				t.Errorf("server = %q, want %q", server, tt.wantServer)
			}
			if !reflect.DeepEqual(tui, tt.wantTUI) {
				t.Errorf("tui = %q, want %q", tui, tt.wantTUI)
			}
		})
	}
}

// An argument SplitArgs does not know runs the agent direct. The error must
// not echo a value: -c overrides can carry secrets.
func TestSplitArgsOptionRejectsUnknown(t *testing.T) {
	secret := "hunter2"
	tests := [][]string{
		{"--approve-for-me"},
		{"--search"},
		{"--search=" + secret},
		{secret},
		{"-c", "k=v", secret},
		{"-c"},
		{"--model"},
		{"-a"},
		{"--sandbox"},
		{"resume"},
		{"fork"},
		{"-a", "never", "exec"},
		{"-c", "k=v", "resume", secret},
	}
	for _, args := range tests {
		_, _, err := SplitArgs(args)
		if err == nil {
			t.Errorf("SplitArgs(%q) = nil error, want one", args)
			continue
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error for %q echoes a value: %v", args[:1], err)
		}
	}
}

// Every argv leo can produce must split, or app-server mode would silently
// never engage for that configuration. The one exception is --approve-for-me:
// codex applies it to the first conversation only, and server settings would
// carry it to every thread after /new.
func TestSplitArgsOptionCoversEveryArgv(t *testing.T) {
	c := Codex{}
	refused := 0
	for _, spec := range argvMatrix(t) {
		args, err := c.Args(spec)
		if err != nil {
			t.Fatalf("Args() error = %v", err)
		}
		for name, argv := range map[string][]string{
			"fresh":  args,
			"resume": c.InteractiveResumeArgs(args, "0199-abc"),
			"fork":   append([]string{"fork", "0199-abc"}, args...),
		} {
			server, tui, err := SplitArgs(argv)
			if slices.Contains(argv, "--approve-for-me") {
				refused++
				if err == nil || !strings.Contains(err.Error(), "--approve-for-me") {
					t.Errorf("%s: SplitArgs(%q) error = %v, want one naming the flag", name, argv, err)
				}
				continue
			}
			if err != nil {
				t.Fatalf("%s: SplitArgs(%q) error = %v", name, argv, err)
			}
			if (name == "fresh") != (len(tui) == 0) {
				t.Errorf("%s: tui = %q", name, tui)
			}
			if len(server)%2 != 0 {
				t.Errorf("%s: server args are not all -c pairs: %q", name, server)
			}
		}
	}
	if refused == 0 {
		t.Error("the matrix produced no --approve-for-me argv")
	}
}
