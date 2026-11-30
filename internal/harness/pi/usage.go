package pi

import (
	"encoding/json"
	"math"

	"github.com/blackpaw-studio/leo/internal/harness"
)

// assistantMessage is the part of a pi assistant message leo reads. The same
// object appears in `--mode json` stdout (message_end, repeated on turn_end)
// and in the session file (a "message" entry).
type assistantMessage struct {
	Role         string          `json:"role"`
	Timestamp    json.RawMessage `json:"timestamp"`
	ResponseID   string          `json:"responseId"`
	Model        string          `json:"model"`
	StopReason   string          `json:"stopReason"`
	ErrorMessage string          `json:"errorMessage"`
	Content      json.RawMessage `json:"content"`
	Usage        *messageUsage   `json:"usage"`
}

// messageUsage is pi-ai's Usage. reasoning is a subset of output, so leo
// does not add it again.
type messageUsage struct {
	Input      *int64 `json:"input"`
	Output     *int64 `json:"output"`
	CacheRead  *int64 `json:"cacheRead"`
	CacheWrite *int64 `json:"cacheWrite"`
	Cost       *struct {
		Total *float64 `json:"total"`
	} `json:"cost"`
}

type contentPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
	ID   string `json:"id"`
}

// messageRecord is one line that carries a whole message: a stdout
// message_end or a session-file message entry.
type messageRecord struct {
	Type    string            `json:"type"`
	Message *assistantMessage `json:"message"`
}

// assistantOf returns the assistant message a line carries, if it is one of
// the two line shapes that carry each message exactly once.
func assistantOf(line []byte) (*assistantMessage, bool) {
	var rec messageRecord
	if json.Unmarshal(line, &rec) != nil || rec.Message == nil || rec.Message.Role != "assistant" {
		return nil, false
	}
	if rec.Type != "message_end" && rec.Type != "message" {
		return nil, false
	}
	return rec.Message, true
}

// key identifies a message across both line shapes: pi stamps each message
// with its creation time, and responseId alone repeats across providers.
func (m *assistantMessage) key() string {
	if len(m.Timestamp) == 0 {
		return ""
	}
	return string(m.Timestamp) + "|" + m.ResponseID
}

func (m *assistantMessage) parts() []contentPart {
	var parts []contentPart
	if json.Unmarshal(m.Content, &parts) != nil {
		return nil
	}
	return parts
}

// text joins the message's text parts.
func (m *assistantMessage) text() string {
	var s string
	if json.Unmarshal(m.Content, &s) == nil {
		return s
	}
	out := ""
	for _, p := range m.parts() {
		if p.Type == "text" {
			out += p.Text
		}
	}
	return out
}

var _ harness.UsageAccounter = Pi{}

type usageAccumulator struct {
	messages, tools     harness.UsageIDs
	turns               int
	input, output       int64
	cost                float64
	hasInput, hasOutput bool
	hasCost             bool
	incomplete          bool
}

func (Pi) NewUsageAccumulator() harness.UsageAccumulator {
	return &usageAccumulator{messages: harness.NewUsageIDs(), tools: harness.NewUsageIDs()}
}

// AddLine folds one stdout or session-file line in. Only whole assistant
// messages count, once each: message_update and turn_end lines repeat usage
// pi already reported on message_end.
func (a *usageAccumulator) AddLine(line []byte) {
	msg, ok := assistantOf(line)
	if !ok {
		return
	}
	if key := msg.key(); key != "" && !a.messages.Add(key) {
		a.incomplete = a.incomplete || a.messages.Overflow
		return
	}
	a.turns, ok = harness.AddInt(a.turns, 1)
	a.incomplete = a.incomplete || !ok
	for _, p := range msg.parts() {
		if p.Type == "toolCall" {
			a.tools.Add(p.ID)
		}
	}
	a.addTokens(msg.Usage)
	a.incomplete = a.incomplete || a.tools.Overflow
}

func (a *usageAccumulator) addTokens(u *messageUsage) {
	if u == nil {
		return
	}
	if input, ok := sumTokens(u.Input, u.CacheRead, u.CacheWrite); !ok {
		a.incomplete = true
	} else if input != nil {
		a.addInput(*input)
	}
	if u.Output != nil {
		if next, ok := harness.AddInt64(a.output, *u.Output); ok {
			a.output, a.hasOutput = next, true
		} else {
			a.incomplete = true
		}
	}
	if u.Cost != nil && u.Cost.Total != nil {
		c := *u.Cost.Total
		if c < 0 || math.IsNaN(c) || math.IsInf(c, 0) {
			a.incomplete = true
			return
		}
		a.cost, a.hasCost = a.cost+c, true
	}
}

func (a *usageAccumulator) addInput(n int64) {
	if next, ok := harness.AddInt64(a.input, n); ok {
		a.input, a.hasInput = next, true
		return
	}
	a.incomplete = true
}

// sumTokens adds the reported counts; nil when none is reported, false when
// one is negative or the sum overflows.
func sumTokens(values ...*int64) (*int64, bool) {
	var total int64
	seen := false
	for _, v := range values {
		if v == nil {
			continue
		}
		next, ok := harness.AddInt64(total, *v)
		if !ok {
			return nil, false
		}
		total, seen = next, true
	}
	if !seen {
		return nil, true
	}
	return &total, true
}

func (a *usageAccumulator) Usage() *harness.Usage {
	if a.turns == 0 && !a.incomplete {
		return nil
	}
	u := harness.Usage{Incomplete: a.incomplete}
	if a.hasInput {
		u.InputTokens = harness.Int64(a.input)
	}
	if a.hasOutput {
		u.OutputTokens = harness.Int64(a.output)
	}
	if a.hasCost {
		u.CostUSD = harness.Float64(a.cost)
	}
	if a.turns > 0 {
		u.Turns = harness.Int(a.turns)
		u.ToolCalls = harness.Int(a.tools.Len())
	}
	return &u
}
