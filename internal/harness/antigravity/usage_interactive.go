package antigravity

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"
	"time"

	"github.com/blackpaw-studio/leo/internal/harness"
)

var _ harness.InteractiveUsageReader = Antigravity{}

// defaultUsageReader serves the daemon: every poll and dispatch shares one
// tail cache over the real filesystem.
var defaultUsageReader = newUsageReader(os.DirFS("/"))

// InteractiveUsage reads the conversation transcript agy keeps for an
// interactive session (<gemini dir>/antigravity-cli/brain/<id>/
// .system_generated/logs/transcript_full.jsonl).
func (Antigravity) InteractiveUsage(ctx context.Context, ref harness.UsageRef, since time.Time) (harness.InteractiveUsage, error) {
	return defaultUsageReader.InteractiveUsage(ctx, ref, since)
}

type usageReader struct{ tail *harness.JSONLUsage }

func newUsageReader(fsys fs.FS) *usageReader { return &usageReader{tail: harness.NewJSONLUsage(fsys)} }

func (r *usageReader) InteractiveUsage(ctx context.Context, ref harness.UsageRef, since time.Time) (harness.InteractiveUsage, error) {
	if err := ctx.Err(); err != nil {
		return harness.InteractiveUsage{}, err
	}
	if !conversationIDRe.MatchString(ref.SessionID) {
		return harness.InteractiveUsage{}, fmt.Errorf("antigravity: %q is not a conversation id", ref.SessionID)
	}
	gemini := ref.AgentDir
	if gemini == "" {
		gemini = geminiDir(ref.Env)
	}
	name := path.Join(strings.TrimPrefix(gemini, "/"), "antigravity-cli", "brain", ref.SessionID, ".system_generated", "logs", "transcript_full.jsonl")
	return r.tail.Read(name, since, newInteractiveFold, stepTime)
}

// stepTime is a transcript step's creation time (second resolution).
func stepTime(line []byte) (time.Time, bool) {
	var s struct {
		CreatedAt string `json:"created_at"`
	}
	if json.Unmarshal(line, &s) != nil || s.CreatedAt == "" {
		return time.Time{}, false
	}
	ts, err := time.Parse(time.RFC3339Nano, s.CreatedAt)
	return ts, err == nil
}

// interactiveFold is the usage accumulator plus the model and context size of
// the last planner response. agy reports cache reads apart from input_tokens,
// so the context the last turn sent is their sum.
type interactiveFold struct {
	acc   harness.UsageAccumulator
	model string
	last  *int64
}

func newInteractiveFold() harness.InteractiveFold {
	return &interactiveFold{acc: Antigravity{}.NewUsageAccumulator()}
}

func (f *interactiveFold) AddLine(line []byte) {
	f.acc.AddLine(line)
	var s struct {
		transcriptStep
		Model     string `json:"model"`
		CacheRead *int64 `json:"cache_read_tokens"`
	}
	if json.Unmarshal(line, &s) != nil || s.Type != stepPlannerResponse {
		return
	}
	if s.Model != "" {
		f.model = s.Model
	}
	if s.Input == nil {
		return
	}
	total := *s.Input
	if s.CacheRead != nil {
		total += *s.CacheRead
	}
	f.last = &total
}

func (f *interactiveFold) Result() harness.InteractiveUsage {
	return harness.InteractiveUsage{Usage: f.acc.Usage(), Model: f.model, LastInputTokens: f.last}
}
