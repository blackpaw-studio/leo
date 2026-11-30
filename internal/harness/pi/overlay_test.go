package pi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/harness"
)

// userDir creates a fake ~/.pi/agent with the given files and points the
// adapter at it.
func userDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "agent")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	return dir
}

// daemonAgentDir is the agent dir a launch with no env of its own links.
func daemonAgentDir(t *testing.T) string {
	t.Helper()
	dir, err := userAgentDir(nil)
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

var testBridge = &LeoMCPBridge{Command: []string{"/bin/leo", "mcp-server"}, ToolTimeout: 32 * time.Minute}

func agentSpec(opts Options) harness.LaunchSpec {
	return harness.LaunchSpec{Kind: harness.KindAgent, Name: "scout", Options: opts}
}

func readMCP(t *testing.T, dir string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "mcp.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("overlay mcp.json: %v\n%s", err, b)
	}
	return m
}

func leoEntry() map[string]any {
	return map[string]any{"command": "/bin/leo", "args": []any{"mcp-server"}, "exposure": "direct", "timeout": float64(1920)}
}

func TestEnvBuildsOverlayMergingUserServersWithLeo(t *testing.T) {
	useCacheDir(t)
	user := userDir(t, map[string]string{
		"mcp.json":      `{"autoEnableCodemode":false,"mcpServers":{"docs":{"url":"https://x/mcp"},"leo":{"command":"stale"}}}`,
		"settings.json": `{}`,
		"auth.json":     `{}`,
	})
	userMCP, _ := os.ReadFile(filepath.Join(user, "mcp.json"))
	info, _ := os.Stat(filepath.Join(user, "mcp.json"))

	env, err := Pi{}.Env(agentSpec(Options{LeoMCP: testBridge}))
	if err != nil {
		t.Fatalf("Env: %v", err)
	}
	ov, _ := overlayDir("agent-scout", daemonAgentDir(t))
	got := readMCP(t, ov)
	want := map[string]any{
		"autoEnableCodemode": false,
		"mcpServers": map[string]any{
			"docs": map[string]any{"url": "https://x/mcp"},
			"leo":  leoEntry(),
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("overlay mcp.json = %#v\nwant %#v", got, want)
	}

	// Every other user entry is a symlink into the user's dir, sessions
	// included (created when the user had none).
	entries, _ := os.ReadDir(ov)
	var links []string
	for _, e := range entries {
		if e.Name() == "mcp.json" || e.Name() == sessionFileName {
			continue
		}
		target, err := os.Readlink(filepath.Join(ov, e.Name()))
		if err != nil {
			t.Fatalf("%s is not a symlink: %v", e.Name(), err)
		}
		if target != filepath.Join(user, e.Name()) {
			t.Errorf("%s -> %s, want %s", e.Name(), target, filepath.Join(user, e.Name()))
		}
		links = append(links, e.Name())
	}
	sort.Strings(links)
	if want := []string{"auth.json", "sessions", "settings.json"}; !reflect.DeepEqual(links, want) {
		t.Errorf("symlinks = %v, want %v", links, want)
	}
	if fi, err := os.Stat(filepath.Join(user, "sessions")); err != nil || !fi.IsDir() {
		t.Errorf("user sessions dir not created: %v", err)
	}

	after, _ := os.ReadFile(filepath.Join(user, "mcp.json"))
	afterInfo, _ := os.Stat(filepath.Join(user, "mcp.json"))
	if string(after) != string(userMCP) || !afterInfo.ModTime().Equal(info.ModTime()) {
		t.Fatal("the user's mcp.json changed")
	}
	if fi, _ := os.Stat(filepath.Join(ov, "mcp.json")); fi.Mode().Perm() != 0o600 {
		t.Errorf("overlay mcp.json mode = %v, want 0600", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(ov); fi.Mode().Perm() != 0o700 {
		t.Errorf("overlay dir mode = %v, want 0700", fi.Mode().Perm())
	}
	if env[EnvSessionFile] != filepath.Join(ov, sessionFileName) {
		t.Errorf("%s = %q", EnvSessionFile, env[EnvSessionFile])
	}
}

func TestEnvOverlayCarriesNoSecrets(t *testing.T) {
	useCacheDir(t)
	userDir(t, nil)
	t.Setenv("LEO_API_TOKEN", "s3cr3t")
	if _, err := (Pi{}).Env(agentSpec(Options{LeoMCP: testBridge})); err != nil {
		t.Fatal(err)
	}
	ov, _ := overlayDir("agent-scout", daemonAgentDir(t))
	b, _ := os.ReadFile(filepath.Join(ov, "mcp.json"))
	if strings.Contains(string(b), "s3cr3t") || strings.Contains(string(b), "LEO_") {
		t.Fatalf("overlay mcp.json carries identity or secrets: %s", b)
	}
}

func TestEnvSecondRunIsANoOp(t *testing.T) {
	useCacheDir(t)
	userDir(t, map[string]string{"mcp.json": `{"mcpServers":{}}`, "settings.json": `{}`})
	spec := agentSpec(Options{LeoMCP: testBridge})
	if _, err := (Pi{}).Env(spec); err != nil {
		t.Fatal(err)
	}
	ov, _ := overlayDir("agent-scout", daemonAgentDir(t))
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(ov, "mcp.json"), old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := (Pi{}).Env(spec); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(filepath.Join(ov, "mcp.json")); !fi.ModTime().Equal(old) {
		t.Fatal("unchanged overlay mcp.json was rewritten")
	}
}

func TestEnvMissingUserMCPGivesLeoOnly(t *testing.T) {
	useCacheDir(t)
	userDir(t, map[string]string{"settings.json": `{}`})
	if _, err := (Pi{}).Env(agentSpec(Options{LeoMCP: testBridge})); err != nil {
		t.Fatal(err)
	}
	ov, _ := overlayDir("agent-scout", daemonAgentDir(t))
	if got := readMCP(t, ov); !reflect.DeepEqual(got, map[string]any{"mcpServers": map[string]any{"leo": leoEntry()}}) {
		t.Fatalf("got %#v", got)
	}
}

func TestEnvMalformedUserMCPFailsNamingTheFile(t *testing.T) {
	useCacheDir(t)
	user := userDir(t, map[string]string{"mcp.json": `{"mcpServers":`})
	_, err := Pi{}.Env(agentSpec(Options{LeoMCP: testBridge}))
	if err == nil || !strings.Contains(err.Error(), filepath.Join(user, "mcp.json")) {
		t.Fatalf("err = %v, want one naming %s", err, filepath.Join(user, "mcp.json"))
	}
}

// A read-only launch carries leo's server only: the user's servers could
// write on its behalf.
func TestEnvReadOnlyOverlayIsLeoOnly(t *testing.T) {
	useCacheDir(t)
	userDir(t, map[string]string{"mcp.json": `{"autoEnableCodemode":true,"mcpServers":{"fs":{"command":"fs"}}}`})
	spec := harness.LaunchSpec{Kind: harness.KindAgent, Name: "r", Dispatched: true, ReadOnly: &harness.ReadOnlySandbox{Workspaces: []string{"/w"}},
		Options: Options{Identity: "dispatch-d-ro", LeoMCP: testBridge}}
	if _, err := (Pi{}).Env(spec); err != nil {
		t.Fatal(err)
	}
	ov, _ := overlayDir("dispatch-d-ro", daemonAgentDir(t))
	if got := readMCP(t, ov); !reflect.DeepEqual(got, map[string]any{"mcpServers": map[string]any{"leo": leoEntry()}}) {
		t.Fatalf("got %#v", got)
	}
}

// Without leo's bridge (a consult) the overlay keeps the user's servers.
func TestEnvWithoutBridgeKeepsUserServers(t *testing.T) {
	useCacheDir(t)
	userDir(t, map[string]string{"mcp.json": `{"mcpServers":{"fs":{"command":"fs"}}}`})
	spec := harness.LaunchSpec{Kind: harness.KindTask, Name: "c", Dispatched: true, Prompt: "q", Options: Options{Identity: "dispatch-d-c"}}
	if _, err := (Pi{}).Env(spec); err != nil {
		t.Fatal(err)
	}
	ov, _ := overlayDir("dispatch-d-c", daemonAgentDir(t))
	if got := readMCP(t, ov); !reflect.DeepEqual(got, map[string]any{"mcpServers": map[string]any{"fs": map[string]any{"command": "fs"}}}) {
		t.Fatalf("got %#v", got)
	}
}

// A user entry that vanished leaves no dangling link; a new one is linked.
func TestEnvRefreshesLinks(t *testing.T) {
	useCacheDir(t)
	user := userDir(t, map[string]string{"settings.json": `{}`, "old.json": `{}`})
	spec := agentSpec(Options{})
	if _, err := (Pi{}).Env(spec); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(user, "old.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(user, "new.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (Pi{}).Env(spec); err != nil {
		t.Fatal(err)
	}
	ov, _ := overlayDir("agent-scout", daemonAgentDir(t))
	if _, err := os.Lstat(filepath.Join(ov, "old.json")); !os.IsNotExist(err) {
		t.Errorf("stale link kept: %v", err)
	}
	if target, err := os.Readlink(filepath.Join(ov, "new.json")); err != nil || target != filepath.Join(user, "new.json") {
		t.Errorf("new entry not linked: %q %v", target, err)
	}
}

func TestEnvWritesContentAddressedExtension(t *testing.T) {
	useCacheDir(t)
	userDir(t, nil)
	if _, err := (Pi{}).Env(agentSpec(Options{})); err != nil {
		t.Fatal(err)
	}
	path, _ := extensionPath()
	b, err := os.ReadFile(path)
	if err != nil || string(b) != string(extensionSource) {
		t.Fatalf("extension at %s: %v", path, err)
	}
}

// A task needs no extension and records no session id (it reads its id from
// pi's JSON stream).
func TestEnvTaskHasNoSessionFile(t *testing.T) {
	useCacheDir(t)
	userDir(t, nil)
	env, err := Pi{}.Env(harness.LaunchSpec{Kind: harness.KindTask, Name: "n", Prompt: "p", Options: Options{LeoMCP: testBridge}})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := env[EnvSessionFile]; ok {
		t.Errorf("task env has %s", EnvSessionFile)
	}
}

// agentDirArg is the --agent-dir a launch's argv points pi at.
func agentDirArg(t *testing.T, spec harness.LaunchSpec) string {
	t.Helper()
	args, err := Pi{}.Args(spec)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--agent-dir" {
			return args[i+1]
		}
	}
	t.Fatalf("no --agent-dir in %q", args)
	return ""
}

// accountDir is a pi agent dir holding one marker file.
func accountDir(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// The overlay links the agent dir the launch's own env names (template,
// task or named environments), as pi would resolve it, not the daemon's:
// a multi-account setup must load each launch's auth, settings and sessions.
func TestEnvLinksTheLaunchEnvsAgentDir(t *testing.T) {
	useCacheDir(t)
	userDir(t, map[string]string{"auth.json": `{}`}) // the daemon's own
	acct := accountDir(t, filepath.Join(t.TempDir(), "acct-b"))
	home := t.TempDir()
	fromHome := accountDir(t, filepath.Join(home, ".pi", "agent"))
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"PI_CODING_AGENT_DIR", map[string]string{"PI_CODING_AGENT_DIR": acct}, acct},
		{"PI_CODING_AGENT_DIR wins over HOME", map[string]string{"PI_CODING_AGENT_DIR": acct, "HOME": home}, acct},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := agentSpec(Options{LeoMCP: testBridge})
			spec.Env = tc.env
			if _, err := (Pi{}).Env(spec); err != nil {
				t.Fatal(err)
			}
			ov := agentDirArg(t, spec)
			if target, err := os.Readlink(filepath.Join(ov, "auth.json")); err != nil || target != filepath.Join(tc.want, "auth.json") {
				t.Fatalf("auth.json -> %q (%v), want %q", target, err, filepath.Join(tc.want, "auth.json"))
			}
		})
	}
	t.Run("HOME", func(t *testing.T) {
		t.Setenv("PI_CODING_AGENT_DIR", "")
		spec := agentSpec(Options{LeoMCP: testBridge})
		spec.Env = map[string]string{"HOME": home}
		if _, err := (Pi{}).Env(spec); err != nil {
			t.Fatal(err)
		}
		ov := agentDirArg(t, spec)
		if target, err := os.Readlink(filepath.Join(ov, "auth.json")); err != nil || target != filepath.Join(fromHome, "auth.json") {
			t.Fatalf("auth.json -> %q (%v), want %q", target, err, filepath.Join(fromHome, "auth.json"))
		}
	})
}

// Two launches of one identity from different agent dirs never share an
// overlay, and a launch's argv and env agree on its overlay.
func TestOverlayIsKeyedBySourceAgentDir(t *testing.T) {
	useCacheDir(t)
	userDir(t, map[string]string{"auth.json": `{}`})
	a := accountDir(t, filepath.Join(t.TempDir(), "acct-a"))
	b := accountDir(t, filepath.Join(t.TempDir(), "acct-b"))
	specA, specB := agentSpec(Options{LeoMCP: testBridge}), agentSpec(Options{LeoMCP: testBridge})
	specA.Env = map[string]string{"PI_CODING_AGENT_DIR": a}
	specB.Env = map[string]string{"PI_CODING_AGENT_DIR": b}
	ovA, ovB := agentDirArg(t, specA), agentDirArg(t, specB)
	if ovA == ovB {
		t.Fatalf("both launches use overlay %q", ovA)
	}
	env, err := (Pi{}).Env(specA)
	if err != nil {
		t.Fatal(err)
	}
	if env[EnvSessionFile] != filepath.Join(ovA, sessionFileName) {
		t.Fatalf("env session file %q is not in argv's overlay %q", env[EnvSessionFile], ovA)
	}
	if _, ok := LeoMCPConfigPath([]string{"--agent-dir", ovA}); !ok {
		t.Fatalf("overlay %q is not recognised as leo's", ovA)
	}
}
