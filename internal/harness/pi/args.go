package pi

import (
	"fmt"
	"slices"
	"strings"

	"github.com/blackpaw-studio/leo/internal/harness"
)

// readOnlyTools is the --tools allowlist of a read-only launch: pi's read
// tools plus leo's MCP tools. An allowlist without an mcp__ entry drops every
// MCP tool from what the model sees (verified on pi 1.7.0), and naming only
// leo's keeps the user's own servers out.
const readOnlyTools = "read,grep,find,ls,mcp__leo__*"

// sessionFlags are the argv flags that select a session; each takes a value.
// --fork is one too: a copy's first launch forks, every later one resumes.
var sessionFlags = []string{"--session-id", "--session", "--fork"}

func (Pi) SessionArgs(s harness.SessionState) []string {
	if s.ID == "" {
		return nil
	}
	switch s.Mode {
	case harness.SessionResume, harness.SessionPinned:
		// --session-id opens the session when it exists and creates it with
		// that id otherwise, so a resume never fails on a session pi had not
		// written yet (--session would exit 1).
		return []string{"--session-id", s.ID}
	default:
		return nil
	}
}

func (p Pi) Args(spec harness.LaunchSpec) ([]string, error) {
	opts, ok := spec.Options.(Options)
	if !ok {
		return nil, fmt.Errorf("pi: spec.Options is %T, want pi.Options", spec.Options)
	}
	if len(spec.Channels) > 0 || len(spec.DevChannels) > 0 {
		return nil, fmt.Errorf("pi: channel plugins are not supported; use leo's MCP tools for messaging")
	}
	if spec.Kind != harness.KindAgent && spec.Kind != harness.KindTask {
		return nil, fmt.Errorf("pi: %s launches are not supported", spec.Kind)
	}
	identity, err := launchIdentity(spec, opts)
	if err != nil {
		return nil, err
	}
	overlay, err := overlayDir(identity)
	if err != nil {
		return nil, err
	}

	var args []string
	if spec.Kind == harness.KindTask {
		args = append(args, "-p", "--mode", "json")
	}
	args = append(args, commonArgs(spec)...)
	if spec.Kind == harness.KindAgent {
		ext, err := extensionPath()
		if err != nil {
			return nil, err
		}
		args = append(args, "-e", ext)
	}
	args = append(args, "--agent-dir", overlay)
	args = append(args, p.SessionArgs(spec.Session)...)
	if spec.Kind == harness.KindTask {
		args = append(args, "--", taskPrompt(spec.Prompt))
	}
	return args, nil
}

// commonArgs are the model, thinking, system-context, tool and trust flags
// shared by every launch kind.
func commonArgs(spec harness.LaunchSpec) []string {
	var args []string
	if spec.Model != "" {
		args = append(args, "--model", spec.Model)
	}
	if spec.Effort != "" {
		args = append(args, "--thinking", spec.Effort)
	}
	if ctx := strings.TrimSpace(spec.SystemContext); ctx != "" {
		args = append(args, "--append-system-prompt", ctx)
	}
	if spec.ReadOnly != nil {
		// Project trust would load a workspace's own extensions, which run
		// arbitrary code: a read-only launch ignores project config. It also
		// loads no other extension but pi's MCP support, since an extension
		// can re-enable bash or register its own writing tools (an explicit
		// -e, such as leo's own, still loads).
		return append(args, "--tools", readOnlyTools, "--no-approve", "-ne", "-e", "builtin:mcp")
	}
	// Trusted for this process only (nothing is written), so pi never stops
	// on its project-trust dialog in a workspace with a .pi/ folder.
	return append(args, "--approve")
}

// taskPrompt keeps pi from reading a prompt as a file: pi attaches a leading
// @path even after --, so such a prompt gets a leading space.
func taskPrompt(prompt string) string {
	if strings.HasPrefix(prompt, "@") {
		return " " + prompt
	}
	return prompt
}

// stripSessionArgs drops every session flag and its value.
func stripSessionArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if slices.Contains(sessionFlags, args[i]) {
			i++
			continue
		}
		out = append(out, args[i])
	}
	return out
}

// InteractiveResumeArgs relaunches the TUI on sessionID.
func (Pi) InteractiveResumeArgs(args []string, sessionID string) []string {
	return append(stripSessionArgs(args), "--session-id", sessionID)
}

// refreshSessionArgs backs the driver's SessionArgsRefresher: the stored id,
// or no session flag once the store is cleared. A copy's pending --fork
// stays until discovery stores the fork's own id: the supervisor refreshes
// before the first launch too, while the store is still empty.
func refreshSessionArgs(args []string, storedID string) []string {
	if storedID == "" && slices.Contains(args, "--fork") {
		return slices.Clone(args)
	}
	out := stripSessionArgs(args)
	if storedID == "" {
		return out
	}
	return append(out, "--session-id", storedID)
}
