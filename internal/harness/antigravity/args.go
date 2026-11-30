package antigravity

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/blackpaw-studio/leo/internal/harness"
)

// conversationFlag resumes a saved agy conversation by ID. agy cannot pin a
// fresh conversation's ID, so leo learns it from the SessionStart hook.
const conversationFlag = "--conversation"

// SessionArgs renders the resume flag; agy has no other session selection.
func (Antigravity) SessionArgs(s harness.SessionState) []string {
	if s.Mode == harness.SessionResume && s.ID != "" {
		return []string{conversationFlag, s.ID}
	}
	return nil
}

// Args renders agy's argv. Tasks run headless (`--print=<prompt>`, JSON
// output); the prompt rides in the --print= token because agy's -p takes a
// value and would otherwise swallow the next flag. Interactive launches run
// the TUI; the driver injects the opening prompt.
func (a Antigravity) Args(spec harness.LaunchSpec) ([]string, error) {
	opts, ok := spec.Options.(Options)
	if !ok {
		return nil, fmt.Errorf("antigravity: spec.Options is %T, want antigravity.Options", spec.Options)
	}
	if len(spec.Channels) > 0 || len(spec.DevChannels) > 0 {
		return nil, fmt.Errorf("antigravity: channel plugins are not supported; use leo's MCP tools for messaging")
	}
	if spec.Session.Mode == harness.SessionPinned {
		return nil, fmt.Errorf("antigravity: cannot start a conversation with a pre-issued ID")
	}
	switch spec.Kind {
	case harness.KindTask:
		if spec.Prompt == "" {
			return nil, fmt.Errorf("antigravity: task prompt is empty")
		}
		args := append([]string{"--output-format", "json"}, commonArgs(spec, opts)...)
		args = append(args, a.SessionArgs(spec.Session)...)
		return append(args, "--print="+spec.Prompt), nil
	case harness.KindAgent:
		args := commonArgs(spec, opts)
		if spec.Workspace != "" {
			args = append(args, trustSettingsArgs(spec.Workspace)...)
		}
		return append(args, a.SessionArgs(spec.Session)...), nil
	default:
		return nil, fmt.Errorf("antigravity: unsupported kind %q", spec.Kind)
	}
}

// commonArgs renders the flags every launch shape shares.
func commonArgs(spec harness.LaunchSpec, opts Options) []string {
	args := []string{}
	if spec.Model != "" {
		args = append(args, "--model", spec.Model)
	}
	if spec.Effort != "" {
		args = append(args, "--effort", spec.Effort)
	}
	if mode := launchMode(spec, opts); mode != "" {
		args = append(args, "--mode", mode)
	}
	if opts.SkipPermissions {
		args = append(args, "--dangerously-skip-permissions")
	}
	for _, d := range dedupe(append(append([]string(nil), spec.AddDirs...), opts.AddDirs...)) {
		args = append(args, "--add-dir", d)
	}
	return args
}

// launchMode is the configured mode; read-only launches always plan.
func launchMode(spec harness.LaunchSpec, opts Options) string {
	if spec.ReadOnly != nil {
		return modePlan
	}
	return opts.Mode
}

// trustSettingsArgs pre-trusts the workspace for this session only, so the
// TUI never blocks on its trust dialog. agy's --settings is never saved, so
// leo writes nothing into the user's agy config (verified 2026-11-29). agy
// records trust by resolved path, so both spellings are listed when a
// symlink is involved.
func trustSettingsArgs(workspace string) []string {
	dirs := []string{workspace}
	if resolved, err := filepath.EvalSymlinks(workspace); err == nil && resolved != workspace {
		dirs = []string{resolved, workspace}
	}
	b, err := json.Marshal(map[string][]string{"trustedWorkspaces": dirs})
	if err != nil {
		return nil // unreachable: a string slice always marshals
	}
	return []string{"--settings", string(b)}
}

func dedupe(items []string) []string {
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, it := range items {
		if it == "" || seen[it] {
			continue
		}
		seen[it] = true
		out = append(out, it)
	}
	return out
}

// InteractiveResumeArgs rewrites a TUI launch to resume sessionID.
func (Antigravity) InteractiveResumeArgs(args []string, sessionID string) []string {
	return refreshSessionArgs(args, sessionID)
}

// refreshSessionArgs strips every session-selection token and, when an ID is
// stored, appends `--conversation <id>`. Never mutates args.
func refreshSessionArgs(args []string, storedID string) []string {
	out := stripSessionArgs(args)
	if storedID == "" {
		return out
	}
	return append(out, conversationFlag, storedID)
}

// sessionValueFlags take the conversation ID as their value.
var sessionValueFlags = map[string]bool{conversationFlag: true, "--resume": true, "-r": true}

func stripSessionArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case sessionValueFlags[a]:
			i++ // skip the value
		case a == "-c" || a == "--continue":
		case hasSessionValuePrefix(a):
		default:
			out = append(out, a)
		}
	}
	return out
}

func hasSessionValuePrefix(a string) bool {
	for f := range sessionValueFlags {
		if strings.HasPrefix(a, f+"=") {
			return true
		}
	}
	return false
}
