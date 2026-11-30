package antigravity

import (
	"errors"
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

// stubInstall replaces the agy exec seam with a recorder that mimics
// `agy plugin install` by copying the staged dir into the plugins dir.
func stubInstall(t *testing.T, fail error) *[]installCall {
	t.Helper()
	var mu sync.Mutex
	calls := &[]installCall{}
	prev := runAgyFn
	runAgyFn = func(env map[string]string, args ...string) ([]byte, error) {
		mu.Lock()
		*calls = append(*calls, installCall{home: env["HOME"], args: append([]string(nil), args...)})
		mu.Unlock()
		if fail != nil {
			return []byte("boom"), fail
		}
		dst := filepath.Join(env["HOME"], ".gemini", "config", "plugins", pluginName)
		if err := os.MkdirAll(dst, 0o755); err != nil {
			return nil, err
		}
		for _, f := range pluginFiles {
			b, err := os.ReadFile(filepath.Join(args[len(args)-1], f))
			if err != nil {
				return nil, err
			}
			if err := os.WriteFile(filepath.Join(dst, f), b, 0o644); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	t.Cleanup(func() { runAgyFn = prev })
	return calls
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
