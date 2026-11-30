package antigravity

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/blackpaw-studio/leo/internal/harness"
	"github.com/blackpaw-studio/leo/internal/harness/tmuxtui"
	"github.com/blackpaw-studio/leo/internal/tmux"
)

// leoExecutableFn names the leo binary the plugin's hooks and MCP server run.
var leoExecutableFn = os.Executable

// Launch diagnoses for screens leo never answers on the user's behalf.
var (
	ErrNotSignedIn    = errors.New("agy is not signed in: run `agy` once and sign in")
	ErrFirstRunSetup  = errors.New("agy has not finished its first-run setup: run `agy` once and complete it")
	conversationIDRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	signInMarkers     = []string{"You are currently not signed in.", "Select login method:"}
	firstRunMarkers   = []string{"Welcome to Antigravity CLI!", "Terms of Service & Data Use"}
	conversationEnvID = "LEO_PROCESS_NAME"
)

// Driver runs agy's TUI in the leo tmux session. agy cannot pin a
// conversation id at launch; the plugin's SessionStart hook records it and
// discovery reads it back. Leo answers no agy dialog: workspace trust rides
// in on argv, and sign-in or first-run screens fail delivery with a
// diagnosis instead.
func (Antigravity) Driver() harness.SessionDriver {
	return tmuxtui.New(tmuxtui.Config{
		Probe:         tmux.AntigravityProfile(),
		RecoverFn:     recoverQuickExitArgs,
		PreLaunchFn:   preLaunch,
		RefreshArgsFn: refreshSessionArgs,
		DiscoverIDFn:  discoverConversationID,
		DiagnoseFn:    diagnosePane,
	})
}

func preLaunch(h harness.SessionHandle) error {
	leoBin, err := leoExecutableFn()
	if err != nil {
		return fmt.Errorf("antigravity: locate leo binary: %w", err)
	}
	return EnsurePlugin(h.Env, leoBin)
}

// recoverQuickExitArgs: a quick exit while resuming means the conversation is
// poisoned — drop it and launch fresh. A fresh launch that exits just clears.
func recoverQuickExitArgs(args []string) ([]string, harness.QuickExitAction) {
	stripped := stripSessionArgs(args)
	if len(stripped) != len(args) {
		return stripped, harness.QuickExitClearAndNoResume
	}
	return stripped, harness.QuickExitClearSession
}

func diagnosePane(pane string) error {
	switch {
	case containsAny(pane, signInMarkers):
		return ErrNotSignedIn
	case containsAny(pane, firstRunMarkers):
		return ErrFirstRunSetup
	default:
		return nil
	}
}

func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// conversationFile is where the SessionStart hook records a session's
// conversation id. The key (a leo process name) is hex-encoded so any name
// is a safe single path element.
func conversationFile(env map[string]string, key string) string {
	return filepath.Join(leoStateDir(env), "sessions", hex.EncodeToString([]byte(key)))
}

// RecordConversation stores id as the conversation of the leo process key.
// Called from the plugin's SessionStart hook inside agy's environment.
func RecordConversation(env map[string]string, key, id string) error {
	if key == "" {
		return errors.New("antigravity: empty session key")
	}
	if !conversationIDRe.MatchString(id) {
		return fmt.Errorf("antigravity: conversation id %q is not a plain token", id)
	}
	path := conversationFile(env, key)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("antigravity: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".conv-*")
	if err != nil {
		return fmt.Errorf("antigravity: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(id + "\n"); err != nil {
		tmp.Close()
		return fmt.Errorf("antigravity: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("antigravity: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("antigravity: %w", err)
	}
	return nil
}

// SessionKey is the key a leo-launched agy records its conversation under.
func SessionKey(env map[string]string, fallback string) string {
	if k := env[conversationEnvID]; k != "" {
		return k
	}
	return fallback
}

// discoverConversationID reads the id SessionStart recorded for this session.
// SessionStart fires at the first prompt (not at launch), so callers poll.
func discoverConversationID(_ context.Context, h harness.SessionHandle, since time.Time) (string, error) {
	return RecordedConversation(h.Env, SessionKey(h.Env, h.Name), since), nil
}

// RecordedConversation is the conversation id recorded for key, counting
// only a record written at or after since; "" when there is none.
func RecordedConversation(env map[string]string, key string, since time.Time) string {
	path := conversationFile(env, key)
	info, err := os.Stat(path)
	if err != nil || info.ModTime().Before(since) {
		return ""
	}
	b, err := os.ReadFile(path) // #nosec G304 -- path built from leo's own state dir
	if err != nil {
		return ""
	}
	id := strings.TrimSpace(string(b))
	if !conversationIDRe.MatchString(id) {
		return ""
	}
	return id
}
