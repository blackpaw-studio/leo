package pi

import (
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/harness"
)

// useCacheDir points the overlay/extension root at a temp dir for one test.
func useCacheDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	prev := cacheDir
	cacheDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { cacheDir = prev })
	return dir
}

func TestArgs(t *testing.T) {
	root := useCacheDir(t)
	ext, err := extensionPath()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ext, root) {
		t.Fatalf("extension path %q is not under the cache root %q", ext, root)
	}
	t.Setenv("PI_CODING_AGENT_DIR", "/users/a/.pi/agent")
	ov := func(identity string) string {
		dir, err := overlayDir(identity, "/users/a/.pi/agent")
		if err != nil || filepath.Dir(dir) != filepath.Join(root, "overlays") {
			t.Fatalf("overlayDir(%q) = %q, %v", identity, dir, err)
		}
		return dir
	}
	agentOv, taskOv, dispOv := ov("agent-scout"), ov("task-nightly"), ov("dispatch-d-1")
	ro := &harness.ReadOnlySandbox{Workspaces: []string{"/w"}}
	tests := []struct {
		name string
		spec harness.LaunchSpec
		want []string
	}{
		{
			name: "bare agent",
			spec: harness.LaunchSpec{Kind: harness.KindAgent, Name: "scout", Options: Options{}},
			want: []string{"--approve", "-e", ext, "--agent-dir", agentOv},
		},
		{
			name: "agent with model, effort and system context",
			spec: harness.LaunchSpec{Kind: harness.KindAgent, Name: "scout", Model: "anthropic/claude-sonnet-4-5", Effort: "xhigh", SystemContext: "be leo", Options: Options{}},
			want: []string{"--model", "anthropic/claude-sonnet-4-5", "--thinking", "xhigh", "--append-system-prompt", "be leo", "--approve", "-e", ext, "--agent-dir", agentOv},
		},
		{
			name: "agent resume",
			spec: harness.LaunchSpec{Kind: harness.KindAgent, Name: "scout", Session: harness.SessionState{Mode: harness.SessionResume, ID: "u-1"}, Options: Options{}},
			want: []string{"--approve", "-e", ext, "--agent-dir", agentOv, "--session-id", "u-1"},
		},
		{
			name: "agent pinned",
			spec: harness.LaunchSpec{Kind: harness.KindAgent, Name: "scout", Session: harness.SessionState{Mode: harness.SessionPinned, ID: "u-2"}, Options: Options{}},
			want: []string{"--approve", "-e", ext, "--agent-dir", agentOv, "--session-id", "u-2"},
		},
		{
			name: "read-only dispatch",
			spec: harness.LaunchSpec{Kind: harness.KindAgent, Name: "ignored", Dispatched: true, ReadOnly: ro, Options: Options{Identity: "dispatch-d-1"}},
			want: []string{"--tools", "read,grep,find,ls,mcp__leo__*", "--no-approve", "-ne", "-e", "builtin:mcp", "-e", ext, "--agent-dir", dispOv},
		},
		{
			name: "task",
			spec: harness.LaunchSpec{Kind: harness.KindTask, Name: "nightly", Model: "openai/gpt-5", Effort: "low", SystemContext: "ctx", Prompt: "do it", Options: Options{}},
			want: []string{"-p", "--mode", "json", "--model", "openai/gpt-5", "--thinking", "low", "--append-system-prompt", "ctx", "--approve", "--agent-dir", taskOv, "--", "do it"},
		},
		{
			name: "task resume",
			spec: harness.LaunchSpec{Kind: harness.KindTask, Name: "nightly", Prompt: "again", Session: harness.SessionState{Mode: harness.SessionResume, ID: "u-3"}, Options: Options{}},
			want: []string{"-p", "--mode", "json", "--approve", "--agent-dir", taskOv, "--session-id", "u-3", "--", "again"},
		},
		{
			// pi reads a leading @ as a file to attach, even after --.
			name: "task prompt starting with @",
			spec: harness.LaunchSpec{Kind: harness.KindTask, Name: "nightly", Prompt: "@here is the plan", Options: Options{}},
			want: []string{"-p", "--mode", "json", "--approve", "--agent-dir", taskOv, "--", " @here is the plan"},
		},
		{
			name: "task prompt starting with a dash",
			spec: harness.LaunchSpec{Kind: harness.KindTask, Name: "nightly", Prompt: "-v means verbose", Options: Options{}},
			want: []string{"-p", "--mode", "json", "--approve", "--agent-dir", taskOv, "--", "-v means verbose"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Pi{}.Args(tt.spec)
			if err != nil {
				t.Fatalf("Args: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("argv\n got %q\nwant %q", got, tt.want)
			}
		})
	}
}

func TestArgsErrors(t *testing.T) {
	useCacheDir(t)
	tests := []struct {
		name string
		spec harness.LaunchSpec
		want string
	}{
		{"wrong options type", harness.LaunchSpec{Kind: harness.KindAgent, Name: "a", Options: 3}, "pi: spec.Options is int, want pi.Options"},
		{"channels", harness.LaunchSpec{Kind: harness.KindAgent, Name: "a", Channels: []string{"plugin:x@y"}, Options: Options{}}, "pi: channel plugins are not supported; use leo's MCP tools for messaging"},
		{"dispatch without identity", harness.LaunchSpec{Kind: harness.KindAgent, Name: "a", Dispatched: true, Options: Options{}}, "pi: a dispatched launch needs an overlay identity"},
		{"no identity at all", harness.LaunchSpec{Kind: harness.KindAgent, Options: Options{}}, "pi: launch has no name to key its agent dir"},
		{"unknown kind", harness.LaunchSpec{Kind: "other", Name: "a", Options: Options{}}, "pi: other launches are not supported"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Pi{}.Args(tt.spec)
			if err == nil || err.Error() != tt.want {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

// Identities that are not a plain path element still get one directory of
// their own under the overlay root, never a path that escapes it.
func TestOverlayDirStaysUnderRoot(t *testing.T) {
	root := useCacheDir(t)
	for _, id := range []string{"agent-../../etc", "agent-a/b", "..", ".", "agent-ok"} {
		dir, err := overlayDir(id, "/src/agent")
		if err != nil {
			t.Fatal(err)
		}
		if filepath.Dir(dir) != filepath.Join(root, "overlays") {
			t.Errorf("overlayDir(%q) = %q, want a direct child of %q", id, dir, filepath.Join(root, "overlays"))
		}
	}
	a, _ := overlayDir("agent-a/b", "/src/agent")
	b, _ := overlayDir("agent-a_b", "/src/agent")
	if a == b {
		t.Errorf("distinct identities share %q", a)
	}
}

// Every interactive launch loads leo's extension exactly once: it is what
// keeps TMUX out of the agent's bash commands (a bare `tmux kill-server`
// there would kill leo's server). One-shot tasks run outside tmux.
func TestArgsLoadExtensionOnceForEveryInteractiveLaunch(t *testing.T) {
	useCacheDir(t)
	ext, _ := extensionPath()
	for _, spec := range []harness.LaunchSpec{
		{Kind: harness.KindAgent, Name: "a", Options: Options{}},
		{Kind: harness.KindAgent, Name: "a", Dispatched: true, Options: Options{Identity: "dispatch-d-2"}},
		{Kind: harness.KindAgent, Name: "a", Session: harness.SessionState{Mode: harness.SessionResume, ID: "x"}, Options: Options{}},
	} {
		got, err := Pi{}.Args(spec)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for i := 0; i+1 < len(got); i++ {
			if got[i] == "-e" && got[i+1] == ext {
				count++
			}
		}
		if count != 1 {
			t.Errorf("dispatched=%v: extension loaded %d times in %q, want once", spec.Dispatched, count, got)
		}
	}
	got, _ := Pi{}.Args(harness.LaunchSpec{Kind: harness.KindTask, Name: "t", Prompt: "p", Options: Options{}})
	if slices.Contains(got, "-e") {
		t.Errorf("task argv loads the extension: %q", got)
	}
}

// pi fails with `setRawMode ENOENT` when its stderr is redirected inside the
// pane, so no launch may carry a redirection.
func TestArgsNeverRedirectStderr(t *testing.T) {
	useCacheDir(t)
	for _, spec := range []harness.LaunchSpec{
		{Kind: harness.KindAgent, Name: "a", Options: Options{}},
		{Kind: harness.KindTask, Name: "t", Prompt: "p", Options: Options{}},
	} {
		got, _ := Pi{}.Args(spec)
		if cmd := harness.ShellCommand(append([]string{"pi"}, got...)); strings.Contains(cmd, "2>") {
			t.Errorf("launch redirects stderr: %s", cmd)
		}
	}
}

func TestSessionArgs(t *testing.T) {
	tests := []struct {
		s    harness.SessionState
		want []string
	}{
		{harness.SessionState{}, nil},
		{harness.SessionState{Mode: harness.SessionNone, ID: "x"}, nil},
		{harness.SessionState{Mode: harness.SessionResume, ID: "x"}, []string{"--session-id", "x"}},
		{harness.SessionState{Mode: harness.SessionPinned, ID: "y"}, []string{"--session-id", "y"}},
	}
	for _, tt := range tests {
		if got := (Pi{}).SessionArgs(tt.s); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("SessionArgs(%+v) = %q, want %q", tt.s, got, tt.want)
		}
	}
}

func TestInteractiveResumeArgsReplacesSession(t *testing.T) {
	base := []string{"--model", "m", "-e", "/x.ts", "--agent-dir", "/ov"}
	for _, in := range [][]string{
		base,
		append(slices.Clone(base), "--session-id", "old"),
		append(slices.Clone(base), "--session", "old"),
	} {
		got := Pi{}.InteractiveResumeArgs(in, "new")
		want := append(slices.Clone(base), "--session-id", "new")
		if !reflect.DeepEqual(got, want) {
			t.Errorf("InteractiveResumeArgs(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRefreshSessionArgs(t *testing.T) {
	base := []string{"--approve", "-e", "/x.ts", "--agent-dir", "/ov"}
	stale := append(slices.Clone(base), "--session-id", "old")
	if got := refreshSessionArgs(stale, ""); !reflect.DeepEqual(got, base) {
		t.Errorf("cleared store: got %q, want %q", got, base)
	}
	if got := refreshSessionArgs(base, "u-9"); !reflect.DeepEqual(got, append(slices.Clone(base), "--session-id", "u-9")) {
		t.Errorf("stored id: got %q", got)
	}
	if got := refreshSessionArgs(stale, "u-9"); !reflect.DeepEqual(got, append(slices.Clone(base), "--session-id", "u-9")) {
		t.Errorf("stale id replaced: got %q", got)
	}
	if !reflect.DeepEqual(base, []string{"--approve", "-e", "/x.ts", "--agent-dir", "/ov"}) {
		t.Errorf("input mutated: %q", base)
	}
}
