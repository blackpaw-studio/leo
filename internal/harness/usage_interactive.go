package harness

import (
	"context"
	"time"
)

// UsageRef locates one interactive session's native usage record.
type UsageRef struct {
	// SessionID is the harness's own session (conversation) id.
	SessionID string
	// Workspace is the session's working directory.
	Workspace string
	// AgentDir is the harness's resolved config or data dir for the session,
	// when the harness has one the Env alone does not give.
	AgentDir string
	// Env is the launch's own env layers, which decide where the harness keeps
	// its files (an overridden agent dir, a data home).
	Env map[string]string
}

// InteractiveUsage is what a reader found for one session.
type InteractiveUsage struct {
	// Usage totals the session's turns; nil when nothing was recorded.
	Usage *Usage
	// Model is the model the session last ran; empty when unknown.
	Model string
	// LastInputTokens is the input size of the last turn, nil when unknown.
	LastInputTokens *int64
}

// InteractiveUsageReader is deliberately optional, like UsageAccounter: a
// harness whose interactive sessions leave a native usage record implements
// it, and its agents and dispatches report usage without any bridge.
//
// InteractiveUsage totals the entries stamped at or after since (the zero
// time means the whole session). A session whose record is not there yet
// wraps fs.ErrNotExist; any other error means the record could not be read.
// Neither is fatal: callers keep what they last knew.
type InteractiveUsageReader interface {
	InteractiveUsage(ctx context.Context, ref UsageRef, since time.Time) (InteractiveUsage, error)
}
