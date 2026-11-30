package cli

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/blackpaw-studio/leo/internal/harness"
)

// agyMinVersion is the agy release the antigravity harness was verified
// against (docs/plans/2026-11-29-antigravity-harness.md, Step 1).
const agyMinVersion = "1.5.20"

// agyProbeTimeout bounds each agy probe. A quarantined Homebrew cask binary
// hangs silently in _dyld_start instead of failing.
var agyProbeTimeout = 15 * time.Second

// agyDoctorDeps are reportAntigravity's seams.
type agyDoctorDeps struct {
	goos     string
	lookPath func(string) (string, error)
	resolve  func(string) (string, error)
	// run returns the command's combined output; err is non-nil on a
	// non-zero exit or when ctx expires.
	run func(ctx context.Context, name string, args ...string) ([]byte, error)
}

func defaultAgyDoctorDeps() agyDoctorDeps {
	return agyDoctorDeps{
		goos:     runtime.GOOS,
		lookPath: exec.LookPath,
		resolve:  filepath.EvalSymlinks,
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

// reportAntigravity prints whether agy is installed, answers, is recent
// enough, and is signed in. Only called when the config uses antigravity.
func reportAntigravity(ctx context.Context, deps agyDoctorDeps) {
	info.Println("Antigravity (agy):")
	path, err := deps.lookPath("agy")
	if err != nil {
		warn.Println("  agy: not found (install: brew install --cask antigravity-cli)")
		return
	}
	version, ok := agyVersion(ctx, deps, path)
	if !ok {
		return
	}
	if versionLess(version, agyMinVersion) {
		warn.Printf("  agy %s is older than %s; upgrade: brew upgrade --cask antigravity-cli\n", version, agyMinVersion)
	} else {
		success.Printf("  agy: %s (%s)\n", path, version)
	}
	reportAgySignIn(ctx, deps, path)
}

// agyVersion runs `agy --version`; ok=false when the binary did not answer
// (the hang and its quarantine fix are reported here).
func agyVersion(ctx context.Context, deps agyDoctorDeps, path string) (string, bool) {
	pctx, cancel := context.WithTimeout(ctx, agyProbeTimeout)
	defer cancel()
	out, err := deps.run(pctx, path, "--version")
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		warn.Printf("  agy --version did not answer within %s\n", agyProbeTimeout)
		reportAgyQuarantine(ctx, deps, path)
		return "", false
	case err != nil:
		warn.Printf("  agy --version failed: %v\n", err)
		return "", false
	}
	return strings.TrimSpace(string(out)), true
}

// reportAgyQuarantine prints the xattr fix when the cask binary carries the
// quarantine flag (macOS only).
func reportAgyQuarantine(ctx context.Context, deps agyDoctorDeps, path string) {
	if deps.goos != "darwin" {
		return
	}
	dir, bin := agyCaskPaths(deps, path)
	pctx, cancel := context.WithTimeout(ctx, agyProbeTimeout)
	defer cancel()
	if _, err := deps.run(pctx, "xattr", "-p", "com.apple.quarantine", bin); err != nil {
		return
	}
	warn.Println("  the agy binary is quarantined, which makes it hang at launch; fix with:")
	info.Printf("    %s\n", harness.ShellCommand([]string{"xattr", "-dr", "com.apple.quarantine", dir}))
}

// agyCaskPaths is the Caskroom version dir and the real binary behind the
// agy on PATH: Homebrew's agy is a wrapper script in
// <caskroom>/.homebrew-command-wrappers that execs <caskroom>/antigravity.
func agyCaskPaths(deps agyDoctorDeps, path string) (dir, bin string) {
	resolved, err := deps.resolve(path)
	if err != nil {
		resolved = path
	}
	dir = filepath.Dir(resolved)
	if filepath.Base(dir) == ".homebrew-command-wrappers" {
		dir = filepath.Dir(dir)
		return dir, filepath.Join(dir, "antigravity")
	}
	return dir, resolved
}

func reportAgySignIn(ctx context.Context, deps agyDoctorDeps, path string) {
	pctx, cancel := context.WithTimeout(ctx, agyProbeTimeout)
	defer cancel()
	out, err := deps.run(pctx, path, "models")
	switch {
	case err == nil:
		success.Println("  sign-in: ok")
	case strings.Contains(strings.ToLower(string(out)), "sign in"):
		warn.Println("  sign-in: not signed in; run `agy` once and sign in")
		info.Println("    (agents whose env sets GEMINI_API_KEY with modelProvider gemini do not need this)")
	default:
		info.Printf("  sign-in: unknown (agy models failed: %s)\n", lastLine(string(out), err))
	}
}

// lastLine is the last non-blank output line, else err's text.
func lastLine(out string, err error) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if l := strings.TrimSpace(lines[len(lines)-1]); l != "" {
		return l
	}
	return fmt.Sprint(err)
}

// versionLess compares dotted numeric versions; unparsable parts count as 0.
func versionLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		na, nb := versionPart(pa, i), versionPart(pb, i)
		if na != nb {
			return na < nb
		}
	}
	return false
}

func versionPart(parts []string, i int) int {
	if i >= len(parts) {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(parts[i]))
	return n
}
