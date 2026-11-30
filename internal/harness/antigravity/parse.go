package antigravity

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"

	"github.com/blackpaw-studio/leo/internal/harness"
)

// oneshotResult is the single JSON object `agy --output-format json` prints
// (verified on 1.5.20; fixtures in testdata/oneshot_*.json).
type oneshotResult struct {
	ConversationID *string `json:"conversation_id"`
	Status         string  `json:"status"`
	Response       string  `json:"response"`
	Error          string  `json:"error"`
	NumTurns       *int    `json:"num_turns"`
	FinishedReason string  `json:"finished_reason"`
	Usage          *struct {
		Input  *int64 `json:"input_tokens"`
		Output *int64 `json:"output_tokens"`
	} `json:"usage"`
}

// parseOneshot reports whether line is agy's oneshot result object.
func parseOneshot(line []byte) (oneshotResult, bool) {
	var r oneshotResult
	if json.Unmarshal(line, &r) != nil || r.ConversationID == nil || r.Status == "" {
		return oneshotResult{}, false
	}
	return r, true
}

func (r oneshotResult) isError() bool {
	return r.Status == "ERROR" || r.FinishedReason == "error"
}

// ParseEvents reads agy's oneshot output (stdout, or stdout+stderr combined).
// The last result object wins; every other line is skipped, including the
// stderr `error:`/`AGY_ERROR:` lines that duplicate the object's error.
func (a Antigravity) ParseEvents(r io.Reader) (harness.Result, error) {
	output, err := io.ReadAll(r)
	if err != nil {
		return harness.Result{}, err
	}
	var last *oneshotResult
	acc := a.NewUsageAccumulator()
	for _, line := range bytes.Split(output, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if obj, ok := parseOneshot(line); ok {
			last = &obj
			acc.AddLine(line)
		}
	}
	if last == nil {
		return harness.Result{}, nil
	}
	res := harness.Result{
		SessionID: *last.ConversationID,
		Text:      strings.TrimRight(last.Response, "\n"),
		IsError:   last.isError(),
		Usage:     acc.Usage(),
	}
	if res.IsError && last.Error != "" {
		res.Errors = []string{last.Error}
	}
	return res, nil
}
