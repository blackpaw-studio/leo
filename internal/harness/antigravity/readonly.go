package antigravity

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/blackpaw-studio/leo/internal/harness"
)

// Env vars the plugin's hooks read from agy's environment.
const (
	// EnvReadOnly marks a read-only launch: the PreToolUse hook denies shell,
	// write and delegation tools. agy has no OS sandbox and --mode plan does
	// not block writes (verified 2026-11-29). Granted reads are refused on agy
	// (see SupportsReadOnlySandbox); this guard is defense in depth.
	EnvReadOnly = "LEO_READONLY"
	// EnvSystemContext carries LaunchSpec.SystemContext to the SessionStart
	// hook, which injects it as a system message. agy surfaces neither a
	// system-prompt flag nor MCP server instructions to the model.
	EnvSystemContext = "LEO_AGY_SYSTEM_CONTEXT"
)

// SupportsReadOnlySandbox is false: agy cannot be kept from running the
// target workspace's own customizations. It runs <workspace>/.agents/
// hooks.json (and loads the rest of .agents/) whether or not the workspace is
// trusted, in print mode, and for --add-dir roots too (verified 2026-11-29,
// agy 1.5.20); no flag or setting turns that off. A read-granted run would
// execute the target repo's hooks before leo's PreToolUse guard saw a single
// tool call, so leo refuses read grants on agy. The read-only argv (--mode
// plan) and LEO_READONLY guard below stay as defense in depth.
func (Antigravity) SupportsReadOnlySandbox() bool { return false }

// Env is the launch env overlay the plugin's hooks read; nil when there is
// nothing to pass.
func (Antigravity) Env(spec harness.LaunchSpec) (map[string]string, error) {
	env := map[string]string{}
	if spec.ReadOnly != nil {
		env[EnvReadOnly] = "1"
	}
	if ctx := strings.TrimSpace(spec.SystemContext); ctx != "" {
		env[EnvSystemContext] = ctx
	}
	if len(env) == 0 {
		return nil, nil
	}
	return env, nil
}

type systemMessage struct {
	SystemMessage string `json:"systemMessage"`
}

type injectStep struct {
	SystemMessage systemMessage `json:"systemMessage"`
}

// SessionStartReply is the SessionStart hook's reply: the system context as
// an injected system step, or the pass-through reply when there is none.
func SessionStartReply(systemContext string) []byte {
	if systemContext == "" {
		return PassThroughReply(eventSessionStart)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	reply := map[string][]injectStep{"injectSteps": {{SystemMessage: systemMessage{SystemMessage: systemContext}}}}
	if err := enc.Encode(reply); err != nil {
		return PassThroughReply(eventSessionStart)
	}
	return bytes.TrimRight(buf.Bytes(), "\n")
}
