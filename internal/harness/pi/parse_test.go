package pi

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/harness"
)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestParseEventsOK(t *testing.T) {
	res, err := Pi{}.ParseEvents(bytes.NewReader(readFixture(t, "oneshot_ok.jsonl")))
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionID != "01a22a0f-5141-76b2-bffc-6e779e1c7e71" {
		t.Errorf("SessionID = %q", res.SessionID)
	}
	if res.Text != "TOOL-RESULT: hello" {
		t.Errorf("Text = %q", res.Text)
	}
	if res.IsError || len(res.Errors) != 0 {
		t.Errorf("IsError = %v, Errors = %v", res.IsError, res.Errors)
	}
	if res.Usage == nil {
		t.Fatal("Usage = nil")
	}
}

func TestParseEventsErrorAfterRetries(t *testing.T) {
	res, err := Pi{}.ParseEvents(bytes.NewReader(readFixture(t, "oneshot_error.jsonl")))
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionID != "01a22a0f-530a-755d-b857-047b9c2213f5" {
		t.Errorf("SessionID = %q", res.SessionID)
	}
	if !res.IsError {
		t.Error("IsError = false for a run whose last attempt errored")
	}
	want := `500: {"message":"fake upstream exploded","type":"server_error"}`
	if len(res.Errors) != 1 || res.Errors[0] != want {
		t.Errorf("Errors = %q, want [%q]", res.Errors, want)
	}
	if res.Text != "" {
		t.Errorf("Text = %q, want empty", res.Text)
	}
}

func TestParseEventsRetryThatRecoversIsNotAnError(t *testing.T) {
	// An errored attempt followed by a successful retry: the run succeeded.
	ok := readFixture(t, "oneshot_ok.jsonl")
	errLines := strings.Split(strings.TrimSpace(string(readFixture(t, "oneshot_error.jsonl"))), "\n")
	okLines := strings.Split(strings.TrimSpace(string(ok)), "\n")
	stream := append([]string{okLines[0]}, errLines[1:12]...) // first failed attempt + auto_retry_start
	stream = append(stream, okLines[1:]...)
	res, err := Pi{}.ParseEvents(strings.NewReader(strings.Join(stream, "\n")))
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError || len(res.Errors) != 0 || res.Text != "TOOL-RESULT: hello" {
		t.Errorf("got IsError=%v Errors=%q Text=%q", res.IsError, res.Errors, res.Text)
	}
}

func TestParseEventsNoStreamIsEmpty(t *testing.T) {
	// A missing API key prints to stderr and exits before any event.
	res, err := Pi{}.ParseEvents(strings.NewReader("No API key found for anthropic.\n"))
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionID != "" || res.Text != "" || res.Usage != nil {
		t.Errorf("got %+v", res)
	}
}

func usageOf(t *testing.T, lines ...[]byte) *harness.Usage {
	t.Helper()
	acc := Pi{}.NewUsageAccumulator()
	for _, line := range lines {
		acc.AddLine(line)
	}
	return acc.Usage()
}

func fixtureLines(t *testing.T, name string) [][]byte {
	t.Helper()
	return bytes.Split(bytes.TrimSpace(readFixture(t, name)), []byte("\n"))
}

func wantUsage(t *testing.T, got *harness.Usage, input, output int64, cost float64, turns, tools int) {
	t.Helper()
	if got == nil {
		t.Fatal("Usage = nil")
	}
	if got.InputTokens == nil || *got.InputTokens != input {
		t.Errorf("InputTokens = %v, want %d", deref(got.InputTokens), input)
	}
	if got.OutputTokens == nil || *got.OutputTokens != output {
		t.Errorf("OutputTokens = %v, want %d", deref(got.OutputTokens), output)
	}
	// Costs are sums of provider floats: compare within a rounding epsilon.
	const costEpsilon = 1e-12
	if got.CostUSD == nil || *got.CostUSD < cost-costEpsilon || *got.CostUSD > cost+costEpsilon {
		t.Errorf("CostUSD = %v, want %g", deref(got.CostUSD), cost)
	}
	if got.Turns == nil || *got.Turns != turns {
		t.Errorf("Turns = %v, want %d", deref(got.Turns), turns)
	}
	if got.ToolCalls == nil || *got.ToolCalls != tools {
		t.Errorf("ToolCalls = %v, want %d", deref(got.ToolCalls), tools)
	}
	if got.Incomplete {
		t.Error("Incomplete = true")
	}
}

func deref[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestUsageSumsAssistantMessagesOnce(t *testing.T) {
	// Two model turns of 11 in / 7 out each, one tool call. The stream also
	// repeats each message's usage on message_update and turn_end lines.
	got := usageOf(t, fixtureLines(t, "oneshot_ok.jsonl")...)
	wantUsage(t, got, 22, 14, 2*2.4999999999999998e-05, 2, 1)
}

func TestUsageCountsCacheTokensAsInput(t *testing.T) {
	line := []byte(`{"type":"message_end","message":{"role":"assistant","timestamp":1,"responseId":"r1","stopReason":"stop","content":[],"usage":{"input":5,"output":3,"cacheRead":100,"cacheWrite":20,"reasoning":2,"cost":{"total":0.5}}}}`)
	wantUsage(t, usageOf(t, line), 125, 3, 0.5, 1, 0)
}

// sessionEntry rewraps a stdout message_end as the session-file entry pi
// writes for the same message.
func sessionEntry(t *testing.T, line []byte, id string) []byte {
	t.Helper()
	var ev struct {
		Message json.RawMessage `json:"message"`
	}
	if err := json.Unmarshal(line, &ev); err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(map[string]any{"type": "message", "id": id, "message": ev.Message})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestUsageReadsSessionFileEntries(t *testing.T) {
	var entries [][]byte
	for i, line := range fixtureLines(t, "oneshot_ok.jsonl") {
		if bytes.HasPrefix(line, []byte(`{"type":"message_end"`)) {
			entries = append(entries, sessionEntry(t, line, "e"+string(rune('a'+i))))
		}
	}
	wantUsage(t, usageOf(t, entries...), 22, 14, 2*2.4999999999999998e-05, 2, 1)
}

func TestUsageIsIdempotentForTheSameMessage(t *testing.T) {
	lines := fixtureLines(t, "oneshot_ok.jsonl")
	var all [][]byte
	all = append(all, lines...)
	all = append(all, lines...) // the same stream replayed
	for _, line := range lines {
		if bytes.HasPrefix(line, []byte(`{"type":"message_end"`)) {
			all = append(all, sessionEntry(t, line, "x")) // and seen again from the session file
		}
	}
	wantUsage(t, usageOf(t, all...), 22, 14, 2*2.4999999999999998e-05, 2, 1)
}

func TestUsageNilWithoutAssistantMessages(t *testing.T) {
	if got := usageOf(t, []byte(`{"type":"session","id":"s"}`), []byte(`not json`)); got != nil {
		t.Errorf("Usage = %+v, want nil", got)
	}
}

func TestUsageMarksNegativeCountsIncomplete(t *testing.T) {
	line := []byte(`{"type":"message_end","message":{"role":"assistant","timestamp":1,"stopReason":"stop","usage":{"input":-1,"output":3,"cost":{"total":0.1}}}}`)
	got := usageOf(t, line)
	if got == nil || !got.Incomplete {
		t.Errorf("Usage = %+v, want Incomplete", got)
	}
}
