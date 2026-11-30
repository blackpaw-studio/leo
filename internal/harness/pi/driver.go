package pi

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/blackpaw-studio/leo/internal/harness"
	"github.com/blackpaw-studio/leo/internal/harness/tmuxtui"
	"github.com/blackpaw-studio/leo/internal/tmux"
)

// ErrNotLoggedIn diagnoses a failed delivery to a pi with no credentials for
// its provider. The leo-turns extension closes a dispatch turn with the same
// text when pi takes a prompt it has no credentials for. Leo never answers
// pi's /login on the user's behalf.
var ErrNotLoggedIn = errors.New("pi is not logged in: run `pi` and /login")

// notLoggedInMarker is the line pi prints when a prompt finds no API key
// (verified on 1.7.0; fixture internal/tmux/testdata/pi_signin.txt).
const notLoggedInMarker = "No API key found for"

// sessionIDPattern accepts a plain session id (pi mints UUIDv7s); anything
// else in the record file is ignored rather than put on argv.
var sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

// abortKeys: Escape alone aborts a pi turn. A second Escape on an idle
// editor opens /tree and Ctrl-C twice exits pi, so the abort is also gated
// on a busy pane.
var abortKeys = []string{"Escape"}

// Driver runs pi's TUI in the leo tmux session. Session ids are discovered:
// the leo-turns extension records pi's id in $LEO_PI_SESSION_FILE at session
// start, and resumes pin it back with --session-id.
func (Pi) Driver() harness.SessionDriver {
	return tmuxtui.New(tmuxtui.Config{
		Probe:           tmux.PiProfile(),
		RecoverFn:       recoverQuickExitArgs,
		RefreshArgsFn:   refreshSessionArgs,
		DiscoverIDFn:    discoverSessionID,
		PreLaunchFn:     clearSessionRecord,
		DiagnoseFn:      diagnosePane,
		AbortKeys:       abortKeys,
		AbortOnlyIfBusy: tmux.PiComposerClassifier,
	})
}

// recoverQuickExitArgs: a quick exit while resuming means the session is
// poisoned — drop it and launch fresh. A fresh launch that exits just clears.
func recoverQuickExitArgs(args []string) ([]string, harness.QuickExitAction) {
	stripped := stripSessionArgs(args)
	if len(stripped) != len(args) {
		return stripped, harness.QuickExitClearAndNoResume
	}
	return stripped, harness.QuickExitClearSession
}

func diagnosePane(pane string) error {
	if strings.Contains(pane, notLoggedInMarker) {
		return ErrNotLoggedIn
	}
	return nil
}

// clearSessionRecord removes the previous launch's session-id record before
// every spawn, so discovery only ever reads one this launch's session start
// wrote: a fresh launch (reset, recreate, a restart after a cleared session)
// would otherwise adopt the last conversation within discovery's slack. The
// env var can come from template env, so only a record in one of leo's
// overlays is removed.
func clearSessionRecord(h harness.SessionHandle) error {
	path := h.Env[EnvSessionFile]
	if path == "" {
		return nil
	}
	if !isOverlaySessionRecord(path) {
		return fmt.Errorf("pi: %s=%s is not in one of leo's overlays; not clearing it", EnvSessionFile, path)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("pi: clearing the session record: %w", err)
	}
	return nil
}

// discoverSessionID reads the id the extension recorded for this launch,
// counting only a record written at or after since.
func discoverSessionID(_ context.Context, h harness.SessionHandle, since time.Time) (string, error) {
	path := h.Env[EnvSessionFile]
	if path == "" {
		return "", nil
	}
	info, err := os.Stat(path)
	if err != nil || info.ModTime().Before(since) {
		return "", nil
	}
	b, err := os.ReadFile(path) // #nosec G304 -- path is leo's own overlay file
	if err != nil {
		return "", nil
	}
	id := strings.TrimSpace(string(b))
	if !sessionIDPattern.MatchString(id) {
		return "", nil
	}
	return id, nil
}
