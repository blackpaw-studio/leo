package opencode

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver; goreleaser builds without CGO

	"github.com/blackpaw-studio/leo/internal/harness"
)

var _ harness.InteractiveUsageReader = Opencode{}

const dbFileName = "opencode.db"

// stepFinishQuery selects a session's finished steps (opencode writes a
// step-finish part when each model call ends) with the model of the message
// they belong to. Part ids are primary keys, so no step is counted twice.
const stepFinishQuery = `
SELECT p.data, COALESCE(json_extract(m.data, '$.modelID'), '')
FROM part p LEFT JOIN message m ON m.id = p.message_id
WHERE p.session_id = ? AND p.time_created >= ? AND json_extract(p.data, '$.type') = 'step-finish'
ORDER BY p.time_created, p.id`

// InteractiveUsage totals a session's step-finish parts in opencode's own
// database. An interactive opencode has no server and no JSON stream, so the
// database is the only record of what it spent. The schema is opencode's
// internal: any read that does not match it is an error, never a zero.
func (Opencode) InteractiveUsage(ctx context.Context, ref harness.UsageRef, since time.Time) (harness.InteractiveUsage, error) {
	path := filepath.Join(dataDir(ref), dbFileName)
	if _, err := os.Stat(path); err != nil {
		return harness.InteractiveUsage{}, fmt.Errorf("opencode: usage database: %w", err)
	}
	db, err := sql.Open("sqlite", readOnlyDSN(path))
	if err != nil {
		return harness.InteractiveUsage{}, fmt.Errorf("opencode: opening usage database: %w", err)
	}
	defer func() { _ = db.Close() }()
	var cutoff int64
	if !since.IsZero() {
		cutoff = since.Add(-harness.UsageSinceSkew).UnixMilli()
	}
	rows, err := db.QueryContext(ctx, stepFinishQuery, ref.SessionID, cutoff)
	if err != nil {
		return harness.InteractiveUsage{}, fmt.Errorf("opencode: reading steps: %w", err)
	}
	defer func() { _ = rows.Close() }()
	fold := &stepFold{}
	for rows.Next() {
		var data, model string
		if err := rows.Scan(&data, &model); err != nil {
			return harness.InteractiveUsage{}, fmt.Errorf("opencode: reading step: %w", err)
		}
		fold.add(data, model)
	}
	if err := rows.Err(); err != nil {
		return harness.InteractiveUsage{}, fmt.Errorf("opencode: reading steps: %w", err)
	}
	return fold.result(), nil
}

// dataDir is opencode's data directory: the ref's, else $XDG_DATA_HOME or
// $HOME/.local/share (launch env first) joined with "opencode".
func dataDir(ref harness.UsageRef) string {
	if ref.AgentDir != "" {
		return ref.AgentDir
	}
	lookup := func(key string) string {
		if v, ok := ref.Env[key]; ok {
			return v
		}
		return os.Getenv(key)
	}
	if xdg := lookup("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, "opencode")
	}
	home := lookup("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	return filepath.Join(home, ".local", "share", "opencode")
}

// readOnlyDSN opens path without ever creating or writing it; opencode owns
// the file and is usually writing it.
func readOnlyDSN(path string) string {
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=busy_timeout(2000)"}
	return u.String()
}

type stepFinish struct {
	Tokens *struct {
		Input     *int64 `json:"input"`
		Output    *int64 `json:"output"`
		Reasoning *int64 `json:"reasoning"`
		Cache     struct {
			Read  *int64 `json:"read"`
			Write *int64 `json:"write"`
		} `json:"cache"`
	} `json:"tokens"`
}

// stepFold totals steps the way the headless accumulator does: input counts
// cache reads and writes, output counts reasoning. Cost is not reported:
// opencode records 0 for every provider it cannot price, which would read as
// a measured $0.00.
type stepFold struct {
	input, output       int64
	hasInput, hasOutput bool
	incomplete          bool
	steps               int
	model               string
	last                *int64
}

func (f *stepFold) add(data, model string) {
	var s stepFinish
	if json.Unmarshal([]byte(data), &s) != nil || s.Tokens == nil {
		f.incomplete = true
		return
	}
	f.steps++
	if model != "" {
		f.model = model
	}
	t := s.Tokens
	in, inOK := sumValues(t.Input, t.Cache.Read, t.Cache.Write)
	out, outOK := sumValues(t.Output, t.Reasoning)
	nextIn, addInOK := harness.AddInt64(f.input, in)
	nextOut, addOutOK := harness.AddInt64(f.output, out)
	if !inOK || !outOK || !addInOK || !addOutOK {
		f.incomplete = true
		return
	}
	if t.Input != nil || t.Cache.Read != nil || t.Cache.Write != nil {
		f.input, f.hasInput = nextIn, true
		f.last = harness.Int64(in)
	}
	if t.Output != nil || t.Reasoning != nil {
		f.output, f.hasOutput = nextOut, true
	}
}

func (f *stepFold) result() harness.InteractiveUsage {
	if f.steps == 0 && !f.incomplete {
		return harness.InteractiveUsage{}
	}
	u := harness.Usage{Incomplete: f.incomplete}
	if f.steps > 0 {
		u.Turns = harness.Int(f.steps)
	}
	if f.hasInput {
		u.InputTokens = harness.Int64(f.input)
	}
	if f.hasOutput {
		u.OutputTokens = harness.Int64(f.output)
	}
	return harness.InteractiveUsage{Usage: &u, Model: f.model, LastInputTokens: f.last}
}
