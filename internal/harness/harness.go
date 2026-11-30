// Package harness defines the coding-agent-neutral contract leo uses to
// drive a coding agent CLI. Adapters (claude today; codex/opencode in later
// plans) translate a fully resolved LaunchSpec into binary-specific argv.
//
// Adapters must not consult leo config: every cascade (model, workspace,
// tool lists, merged system prompt, MCP paths) is resolved by the caller
// before the spec reaches an adapter.
package harness

import (
	"fmt"
	"io"
	"strings"
)

// Kind identifies which leo primitive a launch belongs to. Adapters may
// emit different flags per kind (one-shot task runs vs interactive
// process/agent sessions).
type Kind string

const (
	KindAgent Kind = "agent"
	KindTask  Kind = "task"
)

// SessionMode says how a launch relates to an existing session.
type SessionMode string

const (
	// SessionNone starts a fresh session; the harness picks the ID.
	SessionNone SessionMode = "none"
	// SessionResume continues an existing session by ID.
	SessionResume SessionMode = "resume"
	// SessionPinned starts a fresh session with a pre-issued ID.
	SessionPinned SessionMode = "pinned"
)

// SessionState carries the resolved session decision for a launch.
type SessionState struct {
	Mode SessionMode
	ID   string
}

// LaunchSpec is the harness-neutral description of one coding-agent launch.
type LaunchSpec struct {
	Kind        Kind
	Name        string // process/agent name; empty for tasks
	Model       string // fully resolved
	Effort      string // optional harness-specific reasoning effort
	MaxTurns    int    // 0 = omit the flag (harness default)
	Workspace   string
	AddDirs     []string
	Channels    []string
	DevChannels []string
	Prompt      string // opening prompt (agents) or task prompt; empty for processes
	Session     SessionState
	Options     any // adapter-specific resolved options (e.g. claude.Options)
	// Env is the launch's own env layers (named environments, template or
	// task env, inherited and spawn env), which the harness process sees
	// over the daemon's env. A harness that locates the user's files from
	// env (pi's agent dir) reads them here, falling back to the daemon's
	// env for keys it lacks. Secret-valued keys may be absent; adapters
	// never write it anywhere. Nil when the caller has no such layers.
	Env map[string]string
	// Dispatched identifies a one-off subagent launched by leo_dispatch or
	// leo_consult. Adapters use it to disable their native nested-agent tools.
	Dispatched bool

	// SystemContext is a Leo-injected, harness-neutral system-prompt
	// addendum (messaging + skill-tool awareness). Each adapter renders it
	// via its native channel (claude: --append-system-prompt; codex: -c
	// developer_instructions). Empty to omit. opencode cannot argv-inject
	// and ignores it.
	SystemContext string

	// ReadOnly, when set, runs the launch in the adapter's read-only sandbox
	// (granted cross-workspace reads). Only adapters implementing
	// ReadOnlySandboxer honor it; leo never sets it for any other.
	ReadOnly *ReadOnlySandbox
}

// Result is the parsed outcome of a one-shot run's output stream.
type Result struct {
	SessionID string   // harness-native session/thread ID; empty if none seen
	Text      string   // final result text
	IsError   bool     // the stream carried a fatal error event/flag
	Errors    []string // error messages accumulated from the stream
	Usage     *Usage   // optional measured native usage
}

// ValidateModelFormat is the shared "shape check only" model validation used
// by adapters whose model names are resolved server-side (claude, codex).
// Those catalogs gain aliases and IDs faster than leo ships, so leo rejects
// only what could never be a model name and lets the CLI report the rest.
// Empty string is always valid (harness default).
func ValidateModelFormat(model string) error {
	if model == "" || !strings.ContainsAny(model, " \t") {
		return nil
	}
	return fmt.Errorf("%q is not valid (must not contain whitespace)", model)
}

// Harness translates LaunchSpecs into concrete CLI invocations.
type Harness interface {
	// Name is the registry key (also the config `harness:` value).
	Name() string
	// Binary is the executable to look up / exec.
	Binary() string
	// Args renders the full argv (excluding argv[0]) for a launch.
	Args(spec LaunchSpec) ([]string, error)
	// SessionArgs renders just the session-selection flags, for callers
	// that append session state after a pre-built arg list.
	SessionArgs(s SessionState) []string

	// ValidateModel reports whether the model name is acceptable for this
	// harness. Empty string is always valid (harness default). The error
	// text is embedded verbatim in config validation output, so phrase it
	// as `%q is not valid (…)` with no leading field path.
	ValidateModel(model string) error

	// DecodeOptions strictly decodes a harness_options map into this
	// adapter's typed options struct. Unknown keys and mistyped values are
	// errors. Runtime-only fields (MCP paths, prefixes) are left zero for
	// the caller to fill.
	DecodeOptions(raw map[string]any) (any, error)

	// OptionsSchema describes this adapter's harness_options keys for web
	// form rendering, in render order. Must accept exactly the keys
	// DecodeOptions accepts (schematest.Run locks the two together).
	OptionsSchema() []OptionField

	// SupportsChannels reports whether channel plugins can load in this
	// harness. Only Claude Code hosts channel plugins; others message via
	// leo's MCP tools.
	SupportsChannels() bool

	// ParseEvents parses the harness's one-shot output stream (stdout, or
	// combined stdout+stderr) into a Result. Unparseable lines are skipped,
	// never fatal; EOF is end-of-turn. The error return is reserved for
	// reader failures, not stream content.
	ParseEvents(r io.Reader) (Result, error)

	// Env returns harness-specific extra process env for a launch (merged
	// into the spawn env by the caller; caller-provided env must win on
	// collision). Nil when the harness needs nothing.
	Env(spec LaunchSpec) (map[string]string, error)

	// SupportsKind reports whether this harness can run the given leo
	// primitive. Kinds outside this set must also fail loudly in Args().
	SupportsKind(k Kind) bool

	// Driver returns how leo keeps a live session for this harness and
	// talks to it. Nil while the harness supports no interactive kinds
	// (SupportsKind gates every call site).
	Driver() SessionDriver
}

// EffortValidator is optionally implemented by harnesses that accept an
// effort setting. Keeping it separate preserves compatibility for harnesses
// that do not expose an effort control.
type EffortValidator interface {
	ValidateEffort(effort string) error
}

// TurnHooker is an optional adapter capability for interactive dispatch. It
// returns launch arguments that arrange for reportCmd to run at each native
// turn boundary; callers must type-assert because not every harness supports
// reliable turn hooks.
type TurnHooker interface {
	TurnHooks(reportCmd []string) (args []string, err error)
}

// InteractivePreparer is an optional adapter capability for launch-scoped
// interactive setup that must finish before the TUI starts. env is the
// launch's resolved environment: adapters derive their config directories
// (CLAUDE_CONFIG_DIR, CODEX_HOME) from it rather than from $HOME. leoBin is
// the leo binary any persisted hook should call back into ("" when unknown).
type InteractivePreparer interface {
	PrepareInteractive(env map[string]string, cwd, leoBin string) error
}

// HeadlessPreparer is an optional adapter capability for harness-global
// setup a headless launch (a scheduled task or a headless dispatch) needs
// before it starts, e.g. installing leo's plugin. env and leoBin are as for
// InteractivePreparer.
type HeadlessPreparer interface {
	PrepareHeadless(env map[string]string, leoBin string) error
}

// PrepareHeadless runs h's headless setup when it has any.
func PrepareHeadless(h Harness, env map[string]string, leoBin string) error {
	p, ok := h.(HeadlessPreparer)
	if !ok {
		return nil
	}
	if err := p.PrepareHeadless(env, leoBin); err != nil {
		return fmt.Errorf("preparing %s: %w", h.Name(), err)
	}
	return nil
}

// InteractiveResumer is an optional adapter capability for relaunching an
// interactive (KindAgent) TUI on an existing session: it rewrites the launch
// argv to resume sessionID rather than start fresh. A harness without it
// cannot reopen a dispatch.
type InteractiveResumer interface {
	InteractiveResumeArgs(args []string, sessionID string) []string
}

// FallbackString returns primary if non-empty, else fallback. Callers use
// it to resolve config cascades into a LaunchSpec.
func FallbackString(primary, fallback string) string {
	if primary != "" {
		return primary
	}
	return fallback
}

// FallbackSlice returns primary if non-empty, else fallback.
func FallbackSlice(primary, fallback []string) []string {
	if len(primary) > 0 {
		return primary
	}
	return fallback
}
