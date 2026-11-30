package pi

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/blackpaw-studio/leo/internal/harness"
)

// extensionSource is leo's pi extension: turn reporting for dispatches, the
// session-id record, and the TMUX strip for bash commands.
//
//go:embed extension/leo-turns.ts
var extensionSource []byte

// cacheDir is the root leo keeps pi launch files under: overlay agent dirs
// and the extension. A var so tests point it at a temp dir.
var cacheDir = func() (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cache, "leo", "pi"), nil
}

// plainElement is an identity usable as a directory name as is.
var plainElement = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// overlayDir is the overlay agent dir for one launch identity linking the
// source agent dir: a direct child of <cache>/overlays. An identity that is
// not a plain path element is hex-encoded, so no name can escape the root or
// alias another; the source's hash keeps two launches with different agent
// dirs (accounts) from ever sharing an overlay.
func overlayDir(identity, source string) (string, error) {
	root, err := cacheDir()
	if err != nil {
		return "", fmt.Errorf("pi: resolving cache dir: %w", err)
	}
	name := identity
	if !plainElement.MatchString(identity) {
		name = "x-" + hex.EncodeToString([]byte(identity))
	}
	sum := sha256.Sum256([]byte(filepath.Clean(source)))
	return filepath.Join(root, "overlays", fmt.Sprintf("%s-%x", name, sum[:6])), nil
}

// launchOverlay is spec's overlay dir and the user agent dir it links.
func launchOverlay(spec harness.LaunchSpec, opts Options) (dir, source string, err error) {
	identity, err := launchIdentity(spec, opts)
	if err != nil {
		return "", "", err
	}
	if source, err = userAgentDir(spec.Env); err != nil {
		return "", "", fmt.Errorf("pi: locating the pi agent dir: %w", err)
	}
	if dir, err = overlayDir(identity, source); err != nil {
		return "", "", err
	}
	return dir, source, nil
}

// extensionPath is content-addressed, so an upgraded leo never rewrites a
// file a running pi loaded from an older one.
func extensionPath() (string, error) {
	root, err := cacheDir()
	if err != nil {
		return "", fmt.Errorf("pi: resolving cache dir: %w", err)
	}
	sum := sha256.Sum256(extensionSource)
	return filepath.Join(root, "extensions", fmt.Sprintf("leo-turns-%x.ts", sum[:6])), nil
}

// launchIdentity keys a launch's overlay: one directory per agent, task or
// dispatch, so two launches never race on one mcp.json. Callers set
// Options.Identity for dispatches (their names are not unique); agents and
// tasks fall back to their name, prefixed by kind so an agent called
// "task-x" never shares task x's overlay.
func launchIdentity(spec harness.LaunchSpec, opts Options) (string, error) {
	if opts.Identity != "" {
		return opts.Identity, nil
	}
	if spec.Dispatched {
		return "", fmt.Errorf("pi: a dispatched launch needs an overlay identity")
	}
	if spec.Name == "" {
		return "", fmt.Errorf("pi: launch has no name to key its agent dir")
	}
	if spec.Kind == harness.KindTask {
		return "task-" + spec.Name, nil
	}
	return "agent-" + spec.Name, nil
}

// DispatchIdentity is the overlay identity of dispatch id.
func DispatchIdentity(id string) string { return "dispatch-" + id }

// LeoMCPConfigPath is the overlay mcp.json a pi launch's argv points at, when
// its --agent-dir is one of leo's overlays (a direct child of
// <cache>/overlays); false for any other agent dir, which leo never writes.
func LeoMCPConfigPath(args []string) (string, bool) {
	root, err := cacheDir()
	if err != nil {
		return "", false
	}
	overlays := filepath.Join(root, "overlays")
	for i := 0; i+1 < len(args); i++ {
		if args[i] != "--agent-dir" {
			continue
		}
		dir := filepath.Clean(args[i+1])
		if filepath.Dir(dir) == overlays && plainElement.MatchString(filepath.Base(dir)) {
			return filepath.Join(dir, mcpFileName), true
		}
		return "", false
	}
	return "", false
}

// isOverlaySessionRecord reports whether path is the session-id record of
// one of leo's overlays (<cache>/overlays/<plain>/leo-session-id).
func isOverlaySessionRecord(path string) bool {
	root, err := cacheDir()
	if err != nil {
		return false
	}
	path = filepath.Clean(path)
	dir := filepath.Dir(path)
	return filepath.Base(path) == sessionFileName &&
		filepath.Dir(dir) == filepath.Join(root, "overlays") &&
		plainElement.MatchString(filepath.Base(dir))
}
