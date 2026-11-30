package antigravity

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/blackpaw-studio/leo/internal/harness"
)

type installCall struct {
	home string
	args []string
}

// fakeAgy stands in for the agy binary's plugin commands. Like the real
// agy (1.5.20), install copies the plugin dir and keeps an existing
// enabled/disabled state, and list --json reports that state.
type fakeAgy struct {
	mu       sync.Mutex
	installs []installCall
	lists    []installCall
	fail     error
	disabled bool
	// tamper, when set, rewrites the installed hooks.json after an install.
	tamper []byte
}

// stubInstall replaces the agy exec seam with a fakeAgy and returns its
// install calls.
func stubInstall(t *testing.T, fail error) *[]installCall {
	t.Helper()
	return &stubAgy(t, &fakeAgy{fail: fail}).installs
}

func stubAgy(t *testing.T, f *fakeAgy) *fakeAgy {
	t.Helper()
	prev := runAgyFn
	runAgyFn = f.run
	t.Cleanup(func() { runAgyFn = prev })
	return f
}

func (f *fakeAgy) run(env map[string]string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call := installCall{home: env["HOME"], args: append([]string(nil), args...)}
	dst := filepath.Join(env["HOME"], ".gemini", "config", "plugins", pluginName)
	switch {
	case reflect.DeepEqual(args, []string{"plugin", "list", "--json"}):
		f.lists = append(f.lists, call)
		if _, err := os.Stat(dst); err != nil {
			return []byte("[]\n"), nil
		}
		return []byte(fmt.Sprintf(`[{"name":"leo","enabled":%t,"version":"1.0.0","source":"antigravity","path":%q,"mcpServers":["leo"],"hooks":["leo"]}]`, !f.disabled, dst)), nil
	case len(args) == 3 && args[0] == "plugin" && args[1] == "install":
		f.installs = append(f.installs, call)
		if f.fail != nil {
			return []byte("boom"), f.fail
		}
		if err := os.MkdirAll(dst, 0o755); err != nil {
			return nil, err
		}
		for _, name := range pluginFiles {
			b, err := os.ReadFile(filepath.Join(args[2], name))
			if err != nil {
				return nil, err
			}
			if err := os.WriteFile(filepath.Join(dst, name), b, 0o644); err != nil {
				return nil, err
			}
		}
		if f.tamper != nil {
			return nil, os.WriteFile(filepath.Join(dst, "hooks.json"), f.tamper, 0o644)
		}
		return nil, nil
	}
	return nil, fmt.Errorf("fake agy: unexpected argv %q", args)
}

func TestGeneratedPluginMatchesGolden(t *testing.T) {
	files, err := pluginContents("/opt/leo dir/bin/leo")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range pluginFiles {
		want, err := os.ReadFile(filepath.Join("testdata", "plugin", name))
		if err != nil {
			t.Fatal(err)
		}
		if got := string(files[name]); got != string(want) {
			t.Errorf("%s =\n%s\nwant\n%s", name, got, want)
		}
	}
}

func TestPrepareInteractiveInstallsOnceAndReinstallsOnChange(t *testing.T) {
	calls := stubInstall(t, nil)
	home := t.TempDir()
	env := map[string]string{"HOME": home}
	staged := filepath.Join(home, ".gemini", "leo", "plugin", pluginName)

	if err := (Antigravity{}).PrepareInteractive(env, "/ws", "/usr/local/bin/leo"); err != nil {
		t.Fatal(err)
	}
	want := []installCall{{home: home, args: []string{"plugin", "install", staged}}}
	if !reflect.DeepEqual(*calls, want) {
		t.Fatalf("calls = %+v, want %+v", *calls, want)
	}
	if b, err := os.ReadFile(filepath.Join(staged, "mcp_config.json")); err != nil || !strings.Contains(string(b), `"/usr/local/bin/leo"`) {
		t.Fatalf("staged mcp_config = %s, %v", b, err)
	}

	if err := (Antigravity{}).PrepareInteractive(env, "/ws", "/usr/local/bin/leo"); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 1 {
		t.Fatalf("unchanged content reinstalled: %+v", *calls)
	}

	if err := (Antigravity{}).PrepareInteractive(env, "/ws", "/opt/leo/bin/leo"); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 2 || !reflect.DeepEqual((*calls)[1].args, []string{"plugin", "install", staged}) {
		t.Fatalf("changed leoBin: calls = %+v", *calls)
	}
}

func TestPrepareInteractiveReinstallsWhenPluginRemoved(t *testing.T) {
	calls := stubInstall(t, nil)
	home := t.TempDir()
	env := map[string]string{"HOME": home}
	if err := EnsurePlugin(env, "leo"); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(home, ".gemini", "config", "plugins", pluginName)); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePlugin(env, "leo"); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 2 {
		t.Fatalf("calls = %d, want reinstall after removal", len(*calls))
	}
}

func TestPrepareInteractiveInstallFailureRetriesNextTime(t *testing.T) {
	calls := stubInstall(t, errors.New("exit status 1"))
	env := map[string]string{"HOME": t.TempDir()}
	err := EnsurePlugin(env, "leo")
	if err == nil || !strings.Contains(err.Error(), "agy plugin install") || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
	if err := EnsurePlugin(env, "leo"); err == nil || len(*calls) != 2 {
		t.Fatalf("second attempt err=%v calls=%d, want a retry", err, len(*calls))
	}
}

func TestPrepareInteractiveConcurrentCallsInstallOnce(t *testing.T) {
	calls := stubInstall(t, nil)
	env := map[string]string{"HOME": t.TempDir()}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := EnsurePlugin(env, "leo"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if len(*calls) != 1 {
		t.Fatalf("installs = %d, want 1", len(*calls))
	}
}

func TestEmptyLeoBinFallsBackToPathLeo(t *testing.T) {
	files, err := pluginContents("")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(files["hooks.json"]), `"leo hook antigravity Stop"`) || !strings.Contains(string(files["mcp_config.json"]), `"command": "leo"`) {
		t.Fatalf("hooks=%s mcp=%s", files["hooks.json"], files["mcp_config.json"])
	}
}

func TestPrepareHeadlessInstallsThePlugin(t *testing.T) {
	calls := stubInstall(t, nil)
	home := t.TempDir()
	if err := (Antigravity{}).PrepareHeadless(map[string]string{"HOME": home}, "/opt/leo/bin/leo"); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 1 || (*calls)[0].home != home {
		t.Fatalf("install calls = %+v, want one under %s", *calls, home)
	}
}

// Interactive dispatch requires a TurnHooker; agy's turn reports come from
// the leo plugin, so it adds nothing to the launch argv.
func TestTurnHooksAddNoArgv(t *testing.T) {
	var h harness.Harness = Antigravity{}
	hooker, ok := h.(harness.TurnHooker)
	if !ok {
		t.Fatal("antigravity must support interactive dispatch turn hooks")
	}
	args, err := hooker.TurnHooks([]string{"/opt/leo", "dispatch", "report"})
	if err != nil || len(args) != 0 {
		t.Fatalf("TurnHooks = %q, %v; want no argv", args, err)
	}
}

// A disabled leo plugin stays disabled across reinstalls, and agy would run
// without leo's hooks: refuse the launch and say how to fix it.
func TestEnsurePluginRefusesADisabledPlugin(t *testing.T) {
	f := stubAgy(t, &fakeAgy{disabled: true})
	home := t.TempDir()
	err := EnsurePlugin(map[string]string{"HOME": home}, "leo")
	if err == nil || !strings.Contains(err.Error(), "disabled") || !strings.Contains(err.Error(), "agy plugin enable leo") {
		t.Fatalf("err = %v, want a disabled-plugin refusal naming the fix", err)
	}
	want := []installCall{{home: home, args: []string{"plugin", "list", "--json"}}}
	if !reflect.DeepEqual(f.lists, want) {
		t.Fatalf("list calls = %+v, want %+v", f.lists, want)
	}
	// Unchanged content skips the reinstall but still checks enablement.
	if err := EnsurePlugin(map[string]string{"HOME": home}, "leo"); err == nil {
		t.Fatal("second launch accepted the disabled plugin")
	}
	f.disabled = false
	if err := EnsurePlugin(map[string]string{"HOME": home}, "leo"); err != nil {
		t.Fatalf("after enabling: %v", err)
	}
	if len(f.installs) != 1 {
		t.Fatalf("installs = %d, want 1", len(f.installs))
	}
}

func TestEnsurePluginRefusesWhenAgyDoesNotListIt(t *testing.T) {
	stubInstall(t, nil)
	home := t.TempDir()
	prev := runAgyFn
	runAgyFn = func(env map[string]string, args ...string) ([]byte, error) {
		if args[1] == "list" {
			return []byte(`[{"name":"other","enabled":true}]`), nil
		}
		return prev(env, args...)
	}
	if err := EnsurePlugin(map[string]string{"HOME": home}, "leo"); err == nil || !strings.Contains(err.Error(), "does not list the leo plugin") {
		t.Fatalf("err = %v", err)
	}
	runAgyFn = func(map[string]string, ...string) ([]byte, error) { return []byte("not json"), nil }
	if err := EnsurePlugin(map[string]string{"HOME": home}, "leo"); err == nil || !strings.Contains(err.Error(), "agy plugin list") {
		t.Fatalf("unparseable list err = %v", err)
	}
}

// Installed hooks that differ from leo's (edited, or replaced by another
// plugin of the same name) are reinstalled; if agy still installs something
// else, the launch is refused.
func TestEnsurePluginVerifiesInstalledHooks(t *testing.T) {
	f := stubAgy(t, &fakeAgy{})
	home := t.TempDir()
	env := map[string]string{"HOME": home}
	if err := EnsurePlugin(env, "leo"); err != nil {
		t.Fatal(err)
	}
	hooks := filepath.Join(home, ".gemini", "config", "plugins", pluginName, "hooks.json")
	if err := os.WriteFile(hooks, []byte(`{"leo":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePlugin(env, "leo"); err != nil {
		t.Fatal(err)
	}
	if len(f.installs) != 2 {
		t.Fatalf("installs = %d, want a reinstall over edited hooks", len(f.installs))
	}

	f.tamper = []byte(`{"leo":{}}`)
	if err := os.WriteFile(hooks, f.tamper, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePlugin(env, "leo"); err == nil || !strings.Contains(err.Error(), "hooks.json") {
		t.Fatalf("err = %v, want a refusal naming the mismatched file", err)
	}
}
