package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	piharness "github.com/blackpaw-studio/leo/internal/harness/pi"
)

// piMinVersion is the pi release the pi harness was verified against
// (docs/plans/2026-11-29-pi-harness.md, Step 1).
const piMinVersion = "1.7.0"

const piInstall = "npm install -g @earendil-works/pi-coding-agent"

// piProbeTimeout bounds `pi --version`.
var piProbeTimeout = 15 * time.Second

// piSearchTools are the binaries pi downloads into <agent dir>/bin on first
// start when it finds them neither there nor on PATH.
var piSearchTools = []struct{ bin, brew string }{{"fd", "fd"}, {"rg", "ripgrep"}}

// piDoctorDeps are reportPi's seams.
type piDoctorDeps struct {
	lookPath func(string) (string, error)
	// agentDir is the user's pi agent dir, whose entries leo's overlays link.
	agentDir string
	// run returns the command's combined output; err is non-nil on a
	// non-zero exit or when ctx expires.
	run func(ctx context.Context, name string, args ...string) ([]byte, error)
}

func defaultPiDoctorDeps() piDoctorDeps {
	env := map[string]string{"PI_CODING_AGENT_DIR": os.Getenv("PI_CODING_AGENT_DIR"), "HOME": os.Getenv("HOME")}
	return piDoctorDeps{
		lookPath: exec.LookPath,
		agentDir: piharness.Pi{}.SessionRoot(env),
		run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			cmd := exec.CommandContext(ctx, name, args...) // #nosec G204 -- fixed probe argv
			cmd.WaitDelay = time.Second
			out, err := cmd.CombinedOutput()
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			return out, err
		},
	}
}

// reportPi prints whether pi is installed and recent enough, and whether it
// will download its search tools per launch. Only called when the config
// uses pi.
func reportPi(ctx context.Context, deps piDoctorDeps) {
	info.Println("pi:")
	path, err := deps.lookPath("pi")
	if err != nil {
		warn.Printf("  pi: not found (install: %s)\n", piInstall)
		return
	}
	pctx, cancel := context.WithTimeout(ctx, piProbeTimeout)
	defer cancel()
	out, err := deps.run(pctx, path, "--version")
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		warn.Printf("  pi --version did not answer within %s\n", piProbeTimeout)
		return
	case err != nil:
		warn.Printf("  pi --version failed: %v\n", err)
		return
	}
	version := strings.TrimSpace(string(out))
	if versionLess(version, piMinVersion) {
		warn.Printf("  pi %s is older than %s; upgrade: %s@latest\n", version, piMinVersion, piInstall)
	} else {
		success.Printf("  pi: %s (%s)\n", path, version)
	}
	reportPiSearchTools(deps)
}

// reportPiSearchTools warns about each search tool pi would download on
// first start: leo launches pi on a fresh overlay agent dir, so every new
// overlay (each dispatch) would download it again.
func reportPiSearchTools(deps piDoctorDeps) {
	for _, tool := range piSearchTools {
		if _, err := deps.lookPath(tool.bin); err == nil {
			continue
		}
		if deps.agentDir != "" {
			if _, err := os.Stat(filepath.Join(deps.agentDir, "bin", tool.bin)); err == nil {
				continue
			}
		}
		warn.Printf("  %s is not installed: pi downloads it on first start, into each new leo launch's agent dir; install it (brew install %s)\n", tool.bin, tool.brew)
	}
}
