package antigravity

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/harness"
)

func trustArg(t *testing.T, dirs ...string) string {
	t.Helper()
	b, err := json.Marshal(map[string][]string{"trustedWorkspaces": dirs})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestArgsInteractive(t *testing.T) {
	ws := t.TempDir()
	resolved, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	trust := []string{resolved}
	if resolved != ws {
		trust = append(trust, ws)
	}
	tests := []struct {
		name string
		spec harness.LaunchSpec
		want []string
	}{
		{
			name: "bare",
			spec: harness.LaunchSpec{Kind: harness.KindAgent, Options: Options{}},
			want: []string{},
		},
		{
			name: "every option",
			spec: harness.LaunchSpec{
				Kind: harness.KindAgent, Model: "gemini-3.1-pro-low", Effort: "high", Workspace: ws,
				AddDirs: []string{"/extra", "/shared"},
				Options: Options{Mode: "accept-edits", SkipPermissions: true, AddDirs: []string{"/shared", "/opt"}},
			},
			want: []string{
				"--model", "gemini-3.1-pro-low", "--effort", "high", "--mode", "accept-edits",
				"--dangerously-skip-permissions",
				"--add-dir", "/extra", "--add-dir", "/shared", "--add-dir", "/opt",
				"--settings", trustArg(t, trust...),
			},
		},
		{
			name: "resume appends conversation",
			spec: harness.LaunchSpec{Kind: harness.KindAgent, Options: Options{Mode: "auto"},
				Session: harness.SessionState{Mode: harness.SessionResume, ID: "cid-1"}},
			want: []string{"--mode", "auto", "--conversation", "cid-1"},
		},
		{
			name: "opening prompt stays out of argv",
			spec: harness.LaunchSpec{Kind: harness.KindAgent, Prompt: "hello", Options: Options{}},
			want: []string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := (Antigravity{}).Args(tt.spec)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("args =\n%q\nwant\n%q", got, tt.want)
			}
		})
	}
}

func TestArgsTask(t *testing.T) {
	tests := []struct {
		name string
		spec harness.LaunchSpec
		want []string
	}{
		{
			name: "bare",
			spec: harness.LaunchSpec{Kind: harness.KindTask, Prompt: "-starts with dash\nline two", Workspace: "/ws", Options: Options{}},
			want: []string{"--output-format", "json", "--print=-starts with dash\nline two"},
		},
		{
			name: "options and resume",
			spec: harness.LaunchSpec{
				Kind: harness.KindTask, Prompt: "go", Model: "m", Effort: "max",
				Options: Options{Mode: "plan", SkipPermissions: true, AddDirs: []string{"/a"}},
				Session: harness.SessionState{Mode: harness.SessionResume, ID: "cid-9"},
			},
			want: []string{
				"--output-format", "json", "--model", "m", "--effort", "max", "--mode", "plan",
				"--dangerously-skip-permissions", "--add-dir", "/a",
				"--conversation", "cid-9", "--print=go",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := (Antigravity{}).Args(tt.spec)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("args =\n%q\nwant\n%q", got, tt.want)
			}
		})
	}
}

func TestArgsErrors(t *testing.T) {
	tests := []struct {
		name string
		spec harness.LaunchSpec
		want string
	}{
		{"wrong options type", harness.LaunchSpec{Kind: harness.KindAgent, Options: struct{}{}}, "spec.Options is struct {}"},
		{"pinned session", harness.LaunchSpec{Kind: harness.KindAgent, Options: Options{}, Session: harness.SessionState{Mode: harness.SessionPinned, ID: "x"}}, "pre-issued ID"},
		{"channels", harness.LaunchSpec{Kind: harness.KindAgent, Options: Options{}, Channels: []string{"plugin:x@y"}}, "channel plugins are not supported"},
		{"empty task prompt", harness.LaunchSpec{Kind: harness.KindTask, Options: Options{}}, "task prompt is empty"},
		{"unknown kind", harness.LaunchSpec{Kind: "other", Options: Options{}}, `unsupported kind "other"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := (Antigravity{}).Args(tt.spec)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestSessionArgs(t *testing.T) {
	a := Antigravity{}
	if got := a.SessionArgs(harness.SessionState{Mode: harness.SessionResume, ID: "c"}); !reflect.DeepEqual(got, []string{"--conversation", "c"}) {
		t.Fatalf("resume = %q", got)
	}
	if got := a.SessionArgs(harness.SessionState{Mode: harness.SessionNone}); got != nil {
		t.Fatalf("none = %q", got)
	}
}

func TestInteractiveResumeArgsReplacesSessionTokens(t *testing.T) {
	tests := []struct {
		name string
		in   []string
		want []string
	}{
		{"fresh", []string{"--mode", "auto"}, []string{"--mode", "auto", "--conversation", "new"}},
		{"stale two-token", []string{"--conversation", "old", "--mode", "auto"}, []string{"--mode", "auto", "--conversation", "new"}},
		{"stale equals and aliases", []string{"--conversation=old", "-r", "o2", "--resume=o3", "-c", "--continue", "--mode", "plan"}, []string{"--mode", "plan", "--conversation", "new"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := append([]string(nil), tt.in...)
			got := (Antigravity{}).InteractiveResumeArgs(in, "new")
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %q want %q", got, tt.want)
			}
			if !reflect.DeepEqual(in, tt.in) {
				t.Fatalf("input mutated: %q", in)
			}
		})
	}
}

func TestRefreshSessionArgs(t *testing.T) {
	if got := refreshSessionArgs([]string{"--conversation", "old", "--mode", "auto"}, ""); !reflect.DeepEqual(got, []string{"--mode", "auto"}) {
		t.Fatalf("cleared = %q", got)
	}
	if got := refreshSessionArgs([]string{"--mode", "auto"}, "id"); !reflect.DeepEqual(got, []string{"--mode", "auto", "--conversation", "id"}) {
		t.Fatalf("stored = %q", got)
	}
}

func TestTrustSettingsSkipsMissingWorkspace(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "gone")
	got := trustSettingsArgs(missing)
	if want := []string{"--settings", trustArg(t, missing)}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q want %q", got, want)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("trustSettingsArgs created the workspace")
	}
}
