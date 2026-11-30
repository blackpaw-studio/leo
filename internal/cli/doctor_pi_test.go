package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// piDeps fakes pi's doctor probes: tools found on PATH, files present in the
// agent dir, and `pi --version`'s answer. Every run is recorded.
func piDeps(t *testing.T, onPath map[string]string, version string, versionErr error) (piDoctorDeps, *[]string) {
	t.Helper()
	var calls []string
	return piDoctorDeps{
		lookPath: func(name string) (string, error) {
			if p, ok := onPath[name]; ok {
				return p, nil
			}
			return "", errors.New("not found")
		},
		agentDir: t.TempDir(),
		run: func(_ context.Context, name string, args ...string) ([]byte, error) {
			calls = append(calls, strings.Join(append([]string{name}, args...), " "))
			return []byte(version), versionErr
		},
	}, &calls
}

var piAndTools = map[string]string{"pi": "/opt/homebrew/bin/pi", "fd": "/opt/homebrew/bin/fd", "rg": "/opt/homebrew/bin/rg"}

func TestReportPiHealthy(t *testing.T) {
	deps, calls := piDeps(t, piAndTools, "1.7.0\n", nil)
	out := captureColorOutput(t, func() { reportPi(context.Background(), deps) })
	if !strings.Contains(out, "pi: /opt/homebrew/bin/pi (1.7.0)") || strings.Contains(out, "download") {
		t.Errorf("output:\n%s", out)
	}
	if strings.Join(*calls, "|") != "/opt/homebrew/bin/pi --version" {
		t.Fatalf("probes = %q", *calls)
	}
}

func TestReportPiMissing(t *testing.T) {
	deps, calls := piDeps(t, nil, "", nil)
	out := captureColorOutput(t, func() { reportPi(context.Background(), deps) })
	if !strings.Contains(out, "pi: not found (install: npm install -g @earendil-works/pi-coding-agent)") || len(*calls) != 0 {
		t.Fatalf("output:\n%s\nprobes %q", out, *calls)
	}
}

func TestReportPiTooOld(t *testing.T) {
	deps, _ := piDeps(t, piAndTools, "1.6.4\n", nil)
	out := captureColorOutput(t, func() { reportPi(context.Background(), deps) })
	if !strings.Contains(out, "pi 1.6.4 is older than 1.7.0; upgrade: npm install -g @earendil-works/pi-coding-agent@latest") {
		t.Fatalf("output:\n%s", out)
	}
}

func TestReportPiVersionFails(t *testing.T) {
	deps, _ := piDeps(t, piAndTools, "", errExit1)
	out := captureColorOutput(t, func() { reportPi(context.Background(), deps) })
	if !strings.Contains(out, "pi --version failed") {
		t.Fatalf("output:\n%s", out)
	}
}

// pi downloads fd and rg into its agent dir's bin/ when neither PATH nor
// that dir has them; a leo launch's agent dir is a fresh overlay, so each
// new one would download again.
func TestReportPiWarnsAboutPerLaunchToolDownloads(t *testing.T) {
	deps, _ := piDeps(t, map[string]string{"pi": "/opt/homebrew/bin/pi", "rg": "/opt/homebrew/bin/rg"}, "1.7.0\n", nil)
	out := captureColorOutput(t, func() { reportPi(context.Background(), deps) })
	if !strings.Contains(out, "fd is not installed: pi downloads it on first start") || strings.Contains(out, "rg is not installed") {
		t.Fatalf("output:\n%s", out)
	}

	// A copy in the user's agent dir is linked into every overlay.
	if err := os.MkdirAll(filepath.Join(deps.agentDir, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deps.agentDir, "bin", "fd"), nil, 0o700); err != nil {
		t.Fatal(err)
	}
	out = captureColorOutput(t, func() { reportPi(context.Background(), deps) })
	if strings.Contains(out, "not installed") {
		t.Fatalf("fd in the agent dir still warned:\n%s", out)
	}
}
