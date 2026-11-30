package pi

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"

	"github.com/blackpaw-studio/leo/internal/harness"
)

// maxEventLine bounds one `--mode json` line: a message_end carries the
// whole message, tool results included.
const maxEventLine = 64 << 20

// ParseEvents reads `pi -p --mode json` output (verified on 1.7.0; fixtures
// in testdata/oneshot_*.jsonl). The session id comes from the leading
// session header. pi retries a failed request on its own, emitting a full
// cycle per attempt, so the run's outcome is its last assistant message:
// its text is the result, and stopReason "error" makes the run an error.
// Non-JSON lines (stderr, when combined) are skipped.
func (p Pi) ParseEvents(r io.Reader) (harness.Result, error) {
	var (
		res  harness.Result
		last *assistantMessage
		acc  = p.NewUsageAccumulator()
	)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), maxEventLine)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		if res.SessionID == "" {
			res.SessionID = sessionHeaderID(line)
		}
		acc.AddLine(line)
		var rec messageRecord
		if json.Unmarshal(line, &rec) == nil && rec.Type == "message_end" && rec.Message != nil && rec.Message.Role == "assistant" {
			last = rec.Message
		}
	}
	if err := sc.Err(); err != nil {
		return harness.Result{}, err
	}
	res.Usage = acc.Usage()
	if last == nil {
		return res, nil
	}
	res.Text = strings.TrimRight(last.text(), "\n")
	if last.StopReason == "error" {
		res.IsError = true
		msg := last.ErrorMessage
		if msg == "" {
			msg = "pi turn failed"
		}
		res.Errors = []string{msg}
	}
	return res, nil
}

// sessionHeaderID returns the id of a {"type":"session"} header line.
func sessionHeaderID(line []byte) string {
	var h struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	}
	if json.Unmarshal(line, &h) != nil || h.Type != "session" {
		return ""
	}
	return h.ID
}
