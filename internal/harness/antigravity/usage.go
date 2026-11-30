package antigravity

import (
	"encoding/json"
	"strconv"

	"github.com/blackpaw-studio/leo/internal/harness"
)

// transcriptStep is one line of agy's transcript_full.jsonl.
type transcriptStep struct {
	StepIndex *int   `json:"step_index"`
	Type      string `json:"type"`
	Source    string `json:"source"`
	Content   string `json:"content"`
	Input     *int64 `json:"input_tokens"`
	Output    *int64 `json:"output_tokens"`
	ToolCalls []struct {
		Name string `json:"name"`
	} `json:"tool_calls"`
}

const (
	stepUserInput       = "USER_INPUT"
	stepPlannerResponse = "PLANNER_RESPONSE"
)

// usageAccumulator totals agy usage from either native shape: the oneshot
// result object (one per run), or transcript steps, deduplicated by
// step_index so re-reading a transcript never double counts.
type usageAccumulator struct {
	steps               harness.UsageIDs
	input, output       int64
	hasInput, hasOutput bool
	turns, tools        int
	hasTurns, hasTools  bool
	incomplete          bool
}

func (Antigravity) NewUsageAccumulator() harness.UsageAccumulator {
	return &usageAccumulator{steps: harness.NewUsageIDs()}
}

func (a *usageAccumulator) AddLine(line []byte) {
	if r, ok := parseOneshot(line); ok {
		a.addOneshot(r)
		return
	}
	var s transcriptStep
	if json.Unmarshal(line, &s) != nil || s.StepIndex == nil || s.Type == "" {
		return
	}
	if !a.steps.Add(strconv.Itoa(*s.StepIndex)) {
		if a.steps.Overflow {
			a.incomplete = true
		}
		return
	}
	switch s.Type {
	case stepUserInput:
		a.addTurns(1)
	case stepPlannerResponse:
		a.addTokens(s.Input, s.Output)
		a.addTools(len(s.ToolCalls))
	}
}

func (a *usageAccumulator) addOneshot(r oneshotResult) {
	if r.Usage != nil {
		a.addTokens(r.Usage.Input, r.Usage.Output)
	}
	if r.NumTurns != nil {
		a.addTurns(*r.NumTurns)
	}
}

func (a *usageAccumulator) addTokens(in, out *int64) {
	if in != nil {
		if n, ok := harness.AddInt64(a.input, *in); ok {
			a.input, a.hasInput = n, true
		} else {
			a.incomplete = true
		}
	}
	if out != nil {
		if n, ok := harness.AddInt64(a.output, *out); ok {
			a.output, a.hasOutput = n, true
		} else {
			a.incomplete = true
		}
	}
}

func (a *usageAccumulator) addTurns(n int) {
	if next, ok := harness.AddInt(a.turns, n); ok {
		a.turns, a.hasTurns = next, true
	} else {
		a.incomplete = true
	}
}

func (a *usageAccumulator) addTools(n int) {
	if next, ok := harness.AddInt(a.tools, n); ok {
		a.tools, a.hasTools = next, true
	} else {
		a.incomplete = true
	}
}

func (a *usageAccumulator) Usage() *harness.Usage {
	if !a.hasInput && !a.hasOutput && !a.hasTurns && !a.hasTools && !a.incomplete {
		return nil
	}
	u := harness.Usage{Incomplete: a.incomplete}
	if a.hasInput {
		u.InputTokens = harness.Int64(a.input)
	}
	if a.hasOutput {
		u.OutputTokens = harness.Int64(a.output)
	}
	if a.hasTurns {
		u.Turns = harness.Int(a.turns)
	}
	if a.hasTools {
		u.ToolCalls = harness.Int(a.tools)
	}
	return &u
}
