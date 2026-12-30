package codex

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/harness"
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
			name:       "approve for me",
			args:       []string{"--approve-for-me", "--model", "m"},
			wantServer: []string{"-c", `model="m"`, "-c", `sandbox_mode="workspace-write"`, "-c", `approval_policy="on-request"`, "-c", `approvals_reviewer="auto_review"`},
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

// Codex applies the preset after every -c, wherever the flag stands, and of
// several values for a key the last one counts.
func TestSplitArgsOptionApproveForMeBeatsConfig(t *testing.T) {
	const flag = "--approve-for-me"
	for _, tt := range []struct{ override, want string }{
		{`sandbox_mode="danger-full-access"`, `"workspace-write"`},
		{`approval_policy="never"`, `"on-request"`},
		{`approvals_reviewer="user"`, `"auto_review"`},
	} {
		key, _, _ := strings.Cut(tt.override, "=")
		for _, args := range [][]string{{flag, "-c", tt.override}, {"-c", tt.override, flag}} {
			server, _, err := SplitArgs(args)
			if err != nil {
				t.Fatalf("SplitArgs(%q) error = %v", args, err)
			}
			var got string
			for _, arg := range server {
				if k, v, _ := strings.Cut(arg, "="); k == key {
					got = v
				}
			}
			if got != tt.want {
				t.Errorf("SplitArgs(%q) leaves %s at %s, want %s", args, key, got, tt.want)
			}
		}
	}
}

// Codex refuses these itself, and only a direct launch lets it say so.
func TestSplitArgsOptionRejectsWhatApproveForMeExcludes(t *testing.T) {
	const flag = "--approve-for-me"
	for _, other := range [][]string{
		{"-a", "never"},
		{"--ask-for-approval", "never"},
		{"--sandbox", "read-only"},
		{"-s", "read-only"},
		{"--dangerously-bypass-approvals-and-sandbox"},
		{flag},
	} {
		for _, args := range [][]string{append([]string{flag}, other...), append(slices.Clone(other), flag)} {
			for _, argv := range [][]string{args, append([]string{"resume", "abc"}, args...)} {
				if server, _, err := SplitArgs(argv); err == nil {
					t.Errorf("SplitArgs(%q) = %q, want an error", argv, server)
				}
			}
		}
	}
}

// An argument SplitArgs does not know runs the agent direct. The error must
// not echo a value: -c overrides can carry secrets.
func TestSplitArgsOptionRejectsUnknown(t *testing.T) {
	secret := "hunter2"
	tests := [][]string{
		{"--approve-for-me=" + secret},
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
// never engage for that configuration.
func TestSplitArgsOptionCoversEveryArgv(t *testing.T) {
	c := Codex{}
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
}

func TestAskedModelReadsWhatArgsAsksFor(t *testing.T) {
	for _, model := range []string{"", "gpt-6-luna"} {
		args, err := Codex{}.Args(harness.LaunchSpec{
			Kind: harness.KindAgent, Options: Options{}, Model: model, SystemContext: "--model not-this-one",
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := AskedModel(args); got != model {
			t.Errorf("AskedModel(Args(%q)) = %q", model, got)
		}
	}
}

func TestAskedPermissionsReadsEachPermissionMode(t *testing.T) {
	for mode, want := range map[string]Permissions{
		"":                   {Approval: "never"},
		"read-only":          {Approval: "never", Sandbox: "read-only"},
		"workspace-write":    {Approval: "never", Sandbox: "workspace-write"},
		"danger-full-access": {Approval: "never", Sandbox: "danger-full-access"},
		"approve-for-me":     {Approval: "on-request", Sandbox: "workspace-write", Reviewer: "auto_review"},
	} {
		args, err := Codex{}.Args(harness.LaunchSpec{Kind: harness.KindAgent, Options: Options{PermissionMode: mode}})
		if err != nil {
			t.Fatal(err)
		}
		args = append([]string{"resume", "abc"}, args...)
		if got := AskedPermissions(args); got != want {
			t.Errorf("AskedPermissions(%q) = %+v, want %+v", mode, got, want)
		}
	}
}
