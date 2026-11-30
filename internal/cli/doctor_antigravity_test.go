package cli

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
)

const agyWrapper = "/opt/homebrew/Caskroom/antigravity-cli/1.5.20,672/.homebrew-command-wrappers/agy"

type agyProbe struct {
	out string
	err error
}

// agyDeps fakes the probes by argv, records every call, and fails the test on
// an unexpected one.
func agyDeps(t *testing.T, goos string, probes map[string]agyProbe) (agyDoctorDeps, *[]string) {
	t.Helper()
	var calls []string
	return agyDoctorDeps{
		goos:     goos,
		lookPath: func(string) (string, error) { return "/opt/homebrew/bin/agy", nil },
		resolve:  func(string) (string, error) { return agyWrapper, nil },
		run: func(_ context.Context, name string, args ...string) ([]byte, error) {
			argv := strings.Join(append([]string{name}, args...), " ")
			calls = append(calls, argv)
			p, ok := probes[argv]
			if !ok {
				t.Errorf("unexpected probe %q", argv)
				return nil, errors.New("unexpected")
			}
			return []byte(p.out), p.err
		},
	}, &calls
}

var errExit1 = &exec.ExitError{}

func TestReportAntigravityHealthy(t *testing.T) {
	deps, calls := agyDeps(t, "darwin", map[string]agyProbe{
		"/opt/homebrew/bin/agy --version": {out: "1.5.20\n"},
		"/opt/homebrew/bin/agy models":    {out: "Fetching available models...\ngemini-3.1-pro-low\tGemini 3.1 Pro (Low)\n"},
	})
	out := captureColorOutput(t, func() { reportAntigravity(context.Background(), deps) })
	for _, w := range []string{"agy: /opt/homebrew/bin/agy (1.5.20)", "sign-in: ok"} {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q:\n%s", w, out)
		}
	}
	want := []string{"/opt/homebrew/bin/agy --version", "/opt/homebrew/bin/agy models"}
	if strings.Join(*calls, "|") != strings.Join(want, "|") {
		t.Fatalf("probes = %q, want %q", *calls, want)
	}
}

func TestReportAntigravityMissing(t *testing.T) {
	deps, calls := agyDeps(t, "darwin", nil)
	deps.lookPath = func(string) (string, error) { return "", errors.New("not found") }
	out := captureColorOutput(t, func() { reportAntigravity(context.Background(), deps) })
	if !strings.Contains(out, "agy: not found") || !strings.Contains(out, "brew install --cask antigravity-cli") {
		t.Errorf("output:\n%s", out)
	}
	if len(*calls) != 0 {
		t.Fatalf("no probes without a binary, got %q", *calls)
	}
}

func TestReportAntigravityOldVersion(t *testing.T) {
	deps, _ := agyDeps(t, "linux", map[string]agyProbe{
		"/opt/homebrew/bin/agy --version": {out: "1.5.9\n"},
		"/opt/homebrew/bin/agy models":    {out: "ok\n"},
	})
	out := captureColorOutput(t, func() { reportAntigravity(context.Background(), deps) })
	if !strings.Contains(out, "agy 1.5.9 is older than 1.5.20") {
		t.Errorf("output:\n%s", out)
	}
}

func TestReportAntigravityHangWithQuarantine(t *testing.T) {
	deps, calls := agyDeps(t, "darwin", map[string]agyProbe{
		"/opt/homebrew/bin/agy --version": {err: context.DeadlineExceeded},
		"xattr -p com.apple.quarantine /opt/homebrew/Caskroom/antigravity-cli/1.5.20,672/antigravity": {out: "01c1;6b0cb5aa;;\n"},
	})
	out := captureColorOutput(t, func() { reportAntigravity(context.Background(), deps) })
	for _, w := range []string{
		"agy --version did not answer",
		"xattr -dr com.apple.quarantine /opt/homebrew/Caskroom/antigravity-cli/1.5.20,672\n",
	} {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q:\n%s", w, out)
		}
	}
	if len(*calls) != 2 {
		t.Fatalf("a hung binary must not be probed further, got %q", *calls)
	}
}

func TestReportAntigravityHangWithoutQuarantine(t *testing.T) {
	deps, _ := agyDeps(t, "darwin", map[string]agyProbe{
		"/opt/homebrew/bin/agy --version": {err: context.DeadlineExceeded},
		"xattr -p com.apple.quarantine /opt/homebrew/Caskroom/antigravity-cli/1.5.20,672/antigravity": {err: errExit1},
	})
	out := captureColorOutput(t, func() { reportAntigravity(context.Background(), deps) })
	if !strings.Contains(out, "agy --version did not answer") || strings.Contains(out, "xattr -dr") {
		t.Errorf("output:\n%s", out)
	}
}

func TestReportAntigravitySignedOut(t *testing.T) {
	deps, _ := agyDeps(t, "darwin", map[string]agyProbe{
		"/opt/homebrew/bin/agy --version": {out: "1.5.20\n"},
		"/opt/homebrew/bin/agy models": {
			out: "Fetching available models...\nError: Please sign in to view available models. Launch the CLI without arguments to sign in.\n",
			err: errExit1,
		},
	})
	out := captureColorOutput(t, func() { reportAntigravity(context.Background(), deps) })
	for _, w := range []string{"sign-in: not signed in", "run `agy` once and sign in", "GEMINI_API_KEY"} {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q:\n%s", w, out)
		}
	}
}

func TestReportAntigravityModelsFailsOtherwise(t *testing.T) {
	deps, _ := agyDeps(t, "darwin", map[string]agyProbe{
		"/opt/homebrew/bin/agy --version": {out: "1.5.20\n"},
		"/opt/homebrew/bin/agy models":    {out: "Fetching available models...\nError: network unreachable\n", err: errExit1},
	})
	out := captureColorOutput(t, func() { reportAntigravity(context.Background(), deps) })
	if !strings.Contains(out, "sign-in: unknown (agy models failed: Error: network unreachable)") {
		t.Errorf("output:\n%s", out)
	}
}
