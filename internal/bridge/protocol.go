package bridge

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode"
)

// Command ops (daemon → mod). The wire shape of each is fixed by the mod
// contract in docs/specs/2026-10-03-claude-mod-bridge.md.
const (
	OpDeliver   = "deliver"
	OpCompact   = "compact"
	OpClear     = "clear"
	OpInterrupt = "interrupt"
	// OpSteer submits text into the running turn without waiting for idle
	// ($.prompt.submit with wait:false). The mod acks once it has called
	// submit, not when the prompt is accepted, and acks ok:false with an
	// "unsupported:" prefix when the claude version rejects wait:false.
	OpSteer = "steer"
)

// Report types (mod → daemon).
const (
	ReportHello = "hello"
	ReportAck   = "ack"
	ReportEvent = "event"
	// ReportRequest asks the daemon to act on the agent's behalf (see
	// Hub.SetRequestHandler).
	ReportRequest = "request"
)

// Request ops a ReportRequest may carry.
const (
	// RequestDispatchCancel cancels one of the reporting agent's own
	// dispatches.
	RequestDispatchCancel = "dispatch.cancel"
)

var requestOps = map[string]bool{RequestDispatchCancel: true}

// Event names carried by a ReportEvent.
const (
	EventTurnStart    = "turn.start"
	EventTurnComplete = "turn.complete"
	EventSessionEnd   = "session.end"
	// EventSteerDrop reports that a steer's submit resolved {drop} or
	// rejected after the mod had acked it (command_id, message).
	EventSteerDrop = "steer.drop"

	// Observe events feed the observability API, not dispatch turn state
	// (see observe_reports.go for their payloads). The hub passes them to
	// subscribers unchanged; HookPayload ignores them.
	EventActivity  = "activity"
	EventAttention = "attention"
	EventSubagents = "subagents"
	EventCompact   = "compact"

	// EventEffort reports the effort a main-loop step asked for (Level):
	// the session's setting or the model's default. It feeds a dispatch's
	// observed effort; HookPayload ignores it.
	EventEffort = "effort"
)

// effortLevels are the effort levels an EventEffort may report.
var effortLevels = map[string]bool{"low": true, "medium": true, "high": true, "xhigh": true, "max": true}

var (
	// ErrInvalidCommand wraps every Command.Validate failure.
	ErrInvalidCommand = errors.New("invalid bridge command")
	// ErrInvalidReport wraps every ParseReport failure.
	ErrInvalidReport = errors.New("invalid bridge report")
)

// Command is one instruction for the mod. ID is assigned by the Hub on
// enqueue; callers build commands with Deliver, Compact, Clear or Interrupt.
// Fields foreign to Op are ignored on the wire.
type Command struct {
	ID           string
	Op           string
	Text         string // deliver, steer
	AsUser       bool   // deliver
	Instructions string // compact, optional
}

// Deliver submits text as a prompt. asUser=true frames it as the user's own
// prompt; false lets Claude frame it as a plugin-sent message.
func Deliver(text string, asUser bool) Command {
	return Command{Op: OpDeliver, Text: text, AsUser: asUser}
}

// Compact compacts the conversation, with optional focus instructions.
func Compact(instructions string) Command {
	return Command{Op: OpCompact, Instructions: instructions}
}

// Clear starts a fresh conversation.
func Clear() Command { return Command{Op: OpClear} }

// Interrupt aborts the running turn.
func Interrupt() Command { return Command{Op: OpInterrupt} }

// Steer submits text into the turn that is running now, to be seen at its
// next tool boundary (or run as the next turn if it ends first).
func Steer(text string) Command { return Command{Op: OpSteer, Text: text} }

// Opening is the deliver of an opening prompt: text as the user's own
// prompt, under OpeningID(scope, text).
func Opening(scope, text string) Command {
	cmd := Deliver(text, true)
	cmd.ID = OpeningID(scope, text)
	return cmd
}

// OpeningID is the command id an opening prompt is delivered under: derived
// from its scope (the conversation it opens, or the dispatch it starts) and
// its text, so every re-queue of one opening — a relaunch, a daemon restart
// — is the same command to the mod's dedup (a repeat of one that already
// ran is only re-acked), while a new conversation gets a new id.
func OpeningID(scope, text string) string {
	sum := sha256.Sum256([]byte(scope + "\x00" + text))
	return "open-" + hex.EncodeToString(sum[:16])
}

// Validate reports whether c is a command the mod can execute. It does not
// check ID, which the Hub assigns.
func (c Command) Validate() error {
	switch c.Op {
	case OpDeliver:
		if c.Text == "" {
			return fmt.Errorf("%w: deliver requires text", ErrInvalidCommand)
		}
		return nil
	case OpSteer:
		if c.Text == "" {
			return fmt.Errorf("%w: steer requires text", ErrInvalidCommand)
		}
		return nil
	case OpCompact, OpClear, OpInterrupt:
		return nil
	case "":
		return fmt.Errorf("%w: missing op", ErrInvalidCommand)
	default:
		return fmt.Errorf("%w: unknown op %q", ErrInvalidCommand, c.Op)
	}
}

// Wire shapes, one per op, so each emits exactly its contract fields. In
// particular as_user is always present on deliver, false included.
type (
	wireDeliver struct {
		ID     string `json:"id"`
		Op     string `json:"op"`
		Text   string `json:"text"`
		AsUser bool   `json:"as_user"`
	}
	wireSteer struct {
		ID   string `json:"id"`
		Op   string `json:"op"`
		Text string `json:"text"`
	}
	wireCompact struct {
		ID           string `json:"id"`
		Op           string `json:"op"`
		Instructions string `json:"instructions,omitempty"`
	}
	wireBare struct {
		ID string `json:"id"`
		Op string `json:"op"`
	}
)

func (c Command) wire() any {
	switch c.Op {
	case OpDeliver:
		return wireDeliver{ID: c.ID, Op: c.Op, Text: c.Text, AsUser: c.AsUser}
	case OpSteer:
		return wireSteer{ID: c.ID, Op: c.Op, Text: c.Text}
	case OpCompact:
		return wireCompact{ID: c.ID, Op: c.Op, Instructions: c.Instructions}
	default:
		return wireBare{ID: c.ID, Op: c.Op}
	}
}

// MarshalJSON emits the contract shape for c's op.
func (c Command) MarshalJSON() ([]byte, error) {
	line, err := c.MarshalLine()
	if err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(line, []byte("\n")), nil
}

// MarshalLine encodes c as one NDJSON line, newline included. JSON string
// escaping keeps any newline inside Text off the framing layer. HTML
// escaping is off so the text reads verbatim in logs.
func (c Command) MarshalLine() ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(c.wire()); err != nil {
		return nil, fmt.Errorf("encoding bridge command %s: %w", c.ID, err)
	}
	return buf.Bytes(), nil
}

// Report is one decoded mod → daemon report. Only the fields of its Type
// are populated.
type Report struct {
	Type string

	// hello
	SessionID     string
	ClaudeVersion string
	// Busy is the mod's own view of whether a turn is running; nil when the
	// hello did not say.
	Busy *bool

	// ack
	ID    string
	OK    bool
	Error string

	// event
	Name    string
	Usage   json.RawMessage // a JSON object, or nil when absent
	Reason  string
	Prompt  string // turn.start: the prompt the turn began with
	Message string // turn.complete: the assistant's final message; steer.drop: why it dropped
	// TurnID (turn.start, turn.complete) is the engine's id for the turn:
	// the exact key a Stop is attributed to its turn by.
	TurnID string
	// Folded (turn.complete) lists the steer command ids that folded into
	// the turn at one of its tool boundaries.
	Folded []string
	// CommandID and Origin (turn.start) say what submitted the turn: the
	// command leo sent the mod, when this turn is that command's own, and
	// the submission's origin kind (plugin, composer, ...). steer.drop
	// carries the dropped steer's CommandID.
	CommandID string
	Origin    string
	// EventID is stable across the mod's retries of one event, so a replay
	// can be told from a new event; empty when the mod had none to give.
	EventID string

	// request
	Op         string
	DispatchID string

	// Tokens (turn.complete) is the turn's own token counts; nil when the
	// mod sent none.
	Tokens *TurnTokens
	// Pending (turn.complete) is the background work the turn left in
	// flight; nil when the mod sent none.
	Pending *PendingWork

	// Observe event payloads: exactly the one matching Name is set.
	Activity  *ActivityReport
	Attention *AttentionReport
	Subagents *SubagentsReport
	Compact   *CompactReport

	// Effort (effort events) is the level reported.
	Effort string
}

// reportKeys is the closed set of keys each report type may carry.
var reportKeys = map[string]map[string]bool{
	ReportHello: {"type": true, "session_id": true, "claude_version": true, "busy": true, "subagents": true},
	ReportAck:   {"type": true, "id": true, "ok": true, "error": true},
	ReportEvent: {
		"type": true, "name": true, "event_id": true, "usage": true, "reason": true, "prompt": true, "message": true, "tokens": true, "pending": true,
		"turn_id": true, "command_id": true, "origin": true, "folded": true,
		"tool": true, "summary": true, "state": true, "kind": true, "running": true, "phase": true, "trigger": true, "error": true,
		"level": true,
	},
	ReportRequest: {"type": true, "op": true, "dispatch_id": true},
}

// eventOnlyKeys are event keys valid only for the named events: the prompt
// a turn began with, the final message it ended on, and each observe
// event's payload.
var eventOnlyKeys = map[string][]string{
	"prompt":     {EventTurnStart},
	"command_id": {EventTurnStart, EventSteerDrop},
	"folded":     {EventTurnComplete},
	"origin":     {EventTurnStart},
	"turn_id":    {EventTurnStart, EventTurnComplete},
	"message":    {EventTurnComplete, EventSteerDrop},
	"tokens":     {EventTurnComplete},
	"pending":    {EventTurnComplete},
	"tool":       {EventActivity, EventAttention},
	"summary":    {EventActivity, EventAttention},
	"state":      {EventAttention},
	"kind":       {EventAttention},
	"running":    {EventSubagents},
	"phase":      {EventCompact},
	"trigger":    {EventCompact},
	"error":      {EventCompact},
	"level":      {EventEffort},
}

var eventNames = map[string]bool{
	EventTurnStart:    true,
	EventTurnComplete: true,
	EventSessionEnd:   true,
	EventSteerDrop:    true,
	EventActivity:     true,
	EventAttention:    true,
	EventSubagents:    true,
	EventCompact:      true,
	EventEffort:       true,
}

// ParseReport strictly decodes one report body: a single JSON object of a
// known type carrying only that type's keys, with required keys present and
// every value of the right kind. Anything else wraps ErrInvalidReport.
func ParseReport(body []byte) (Report, error) {
	fields, err := decodeObject(body)
	if err != nil {
		return Report{}, err
	}
	typ, err := stringField(fields, "type", true)
	if err != nil {
		return Report{}, err
	}
	allowed, ok := reportKeys[typ]
	if !ok {
		return Report{}, invalidReport("unknown type %q", typ)
	}
	for key := range fields {
		if !allowed[key] {
			return Report{}, invalidReport("key %q is not valid for %s reports", key, typ)
		}
	}
	switch typ {
	case ReportHello:
		return parseHello(fields)
	case ReportAck:
		return parseAck(fields)
	case ReportRequest:
		return parseRequest(fields)
	default:
		return parseEvent(fields)
	}
}

// Caps on mod-supplied identifiers. Both are stored (the session id per
// agent, event ids in replay caches) and the session id is published, so a
// report cannot make either arbitrarily large.
const (
	MaxSessionIDLen = 128
	MaxEventIDLen   = 256
)

// ValidSessionID reports whether id is a session id the daemon stores and
// publishes: non-empty, at most MaxSessionIDLen, of [A-Za-z0-9._:-] (a
// claude session id is a UUID).
func ValidSessionID(id string) bool {
	if id == "" || len(id) > MaxSessionIDLen {
		return false
	}
	for _, c := range []byte(id) {
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '.', c == '_', c == ':', c == '-':
		default:
			return false
		}
	}
	return true
}

func parseHello(fields map[string]json.RawMessage) (Report, error) {
	sessionID, err := stringField(fields, "session_id", true)
	if err != nil {
		return Report{}, err
	}
	if !ValidSessionID(sessionID) {
		return Report{}, invalidReport("hello session_id must be at most %d of [A-Za-z0-9._:-]", MaxSessionIDLen)
	}
	version, err := stringField(fields, "claude_version", true)
	if err != nil {
		return Report{}, err
	}
	var busy *bool
	if raw, present := fields["busy"]; present {
		var b bool
		if isNull(raw) || json.Unmarshal(raw, &b) != nil {
			return Report{}, invalidReport("hello busy must be a boolean")
		}
		busy = &b
	}
	var subagents *SubagentsReport
	if raw, present := fields["subagents"]; present {
		var n int
		if isNull(raw) || json.Unmarshal(raw, &n) != nil || n < 0 {
			return Report{}, invalidReport("hello subagents must be a count of zero or more")
		}
		subagents = &SubagentsReport{Running: n}
	}
	return Report{Type: ReportHello, SessionID: sessionID, ClaudeVersion: version, Busy: busy, Subagents: subagents}, nil
}

func parseAck(fields map[string]json.RawMessage) (Report, error) {
	id, err := stringField(fields, "id", true)
	if err != nil {
		return Report{}, err
	}
	raw, present := fields["ok"]
	var ok bool
	if !present || isNull(raw) || json.Unmarshal(raw, &ok) != nil {
		return Report{}, invalidReport("ack requires boolean ok")
	}
	msg, err := stringField(fields, "error", false)
	if err != nil {
		return Report{}, err
	}
	return Report{Type: ReportAck, ID: id, OK: ok, Error: msg}, nil
}

func parseRequest(fields map[string]json.RawMessage) (Report, error) {
	op, err := stringField(fields, "op", true)
	if err != nil {
		return Report{}, err
	}
	if !requestOps[op] {
		return Report{}, invalidReport("unknown request op %q", op)
	}
	dispatchID, err := stringField(fields, "dispatch_id", true)
	if err != nil {
		return Report{}, err
	}
	return Report{Type: ReportRequest, Op: op, DispatchID: dispatchID}, nil
}

func parseEvent(fields map[string]json.RawMessage) (Report, error) {
	name, err := stringField(fields, "name", true)
	if err != nil {
		return Report{}, err
	}
	if !eventNames[name] {
		return Report{}, invalidReport("unknown event %q", name)
	}
	for key, only := range eventOnlyKeys {
		if _, present := fields[key]; present && !slices.Contains(only, name) {
			return Report{}, invalidReport("key %q is only valid for %s events", key, strings.Join(only, "/"))
		}
	}
	reason, err := stringField(fields, "reason", false)
	if err != nil {
		return Report{}, err
	}
	prompt, err := stringField(fields, "prompt", false)
	if err != nil {
		return Report{}, err
	}
	message, err := stringField(fields, "message", false)
	if err != nil {
		return Report{}, err
	}
	eventID, err := stringField(fields, "event_id", false)
	if err != nil {
		return Report{}, err
	}
	if len(eventID) > MaxEventIDLen || strings.ContainsFunc(eventID, unicode.IsControl) {
		return Report{}, invalidReport("event_id must be at most %d bytes with no control characters", MaxEventIDLen)
	}
	var usage json.RawMessage
	if raw, present := fields["usage"]; present && !isNull(raw) {
		if _, err := decodeObject(raw); err != nil {
			return Report{}, invalidReport("usage must be a JSON object")
		}
		usage = append(json.RawMessage(nil), raw...)
	}
	turnID, err := idField(fields, "turn_id")
	if err != nil {
		return Report{}, err
	}
	commandID, err := idField(fields, "command_id")
	if err != nil {
		return Report{}, err
	}
	origin, err := originField(fields)
	if err != nil {
		return Report{}, err
	}
	folded, err := foldedField(fields)
	if err != nil {
		return Report{}, err
	}
	if name == EventSteerDrop && commandID == "" {
		return Report{}, invalidReport("steer.drop requires command_id")
	}
	tokens, err := parseTokens(fields)
	if err != nil {
		return Report{}, err
	}
	pending, err := parsePending(fields)
	if err != nil {
		return Report{}, err
	}
	report := Report{Type: ReportEvent, Name: name, Usage: usage, Reason: reason, Prompt: prompt, Message: message, EventID: eventID, TurnID: turnID, CommandID: commandID, Origin: origin, Folded: folded, Tokens: tokens, Pending: pending}
	if err := parseObservePayload(fields, &report); err != nil {
		return Report{}, err
	}
	if name == EventEffort {
		if report.Effort, err = enumField(fields, "level", effortLevels, true); err != nil {
			return Report{}, err
		}
	}
	return report, nil
}

// idField reads an optional identifier the daemon stores and matches on: a
// string of at most MaxEventIDLen bytes with no control characters.
func idField(fields map[string]json.RawMessage, key string) (string, error) {
	id, err := stringField(fields, key, false)
	if err != nil {
		return "", err
	}
	if len(id) > MaxEventIDLen || strings.ContainsFunc(id, unicode.IsControl) {
		return "", invalidReport("%s must be at most %d bytes with no control characters", key, MaxEventIDLen)
	}
	return id, nil
}

// MaxFolded bounds how many steers one turn.complete may report folded. Leo
// keeps one unseen steer per run, so a real report carries one or two.
const MaxFolded = 64

// foldedField reads turn.complete's optional folded list: command ids, each
// a non-empty identifier (see idField).
func foldedField(fields map[string]json.RawMessage) ([]string, error) {
	raw, present := fields["folded"]
	if !present {
		return nil, nil
	}
	var ids []json.RawMessage
	if isNull(raw) || json.Unmarshal(raw, &ids) != nil {
		return nil, invalidReport("folded must be an array of command ids")
	}
	if len(ids) > MaxFolded {
		return nil, invalidReport("folded must list at most %d command ids", MaxFolded)
	}
	out := make([]string, 0, len(ids))
	for _, item := range ids {
		id, err := idField(map[string]json.RawMessage{"folded": item}, "folded")
		if err != nil {
			return nil, err
		}
		if id == "" {
			return nil, invalidReport("folded must not hold an empty command id")
		}
		out = append(out, id)
	}
	return out, nil
}

// maxOriginLen bounds a prompt origin kind (composer, plugin, ...).
const maxOriginLen = 32

// originField reads turn.start's optional origin kind: a short word of
// [A-Za-z0-9._-]. The engine's set of kinds may grow, so none is listed.
func originField(fields map[string]json.RawMessage) (string, error) {
	origin, err := stringField(fields, "origin", false)
	if err != nil {
		return "", err
	}
	if len(origin) > maxOriginLen {
		return "", invalidReport("origin must be at most %d bytes", maxOriginLen)
	}
	for _, c := range []byte(origin) {
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '.', c == '_', c == '-':
		default:
			return "", invalidReport("origin must be of [A-Za-z0-9._-]")
		}
	}
	return origin, nil
}

// decodeObject decodes exactly one JSON object, rejecting trailing values.
func decodeObject(body []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	var fields map[string]json.RawMessage
	if err := dec.Decode(&fields); err != nil {
		return nil, invalidReport("body must be a JSON object: %v", err)
	}
	if fields == nil {
		return nil, invalidReport("body must be a JSON object")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, invalidReport("body must hold exactly one JSON value")
	}
	return fields, nil
}

// stringField reads key as a JSON string. A required key must be present and
// non-empty; an optional key may be absent but must be a string if present.
func stringField(fields map[string]json.RawMessage, key string, required bool) (string, error) {
	raw, present := fields[key]
	if !present {
		if required {
			return "", invalidReport("missing %s", key)
		}
		return "", nil
	}
	var s string
	if isNull(raw) || json.Unmarshal(raw, &s) != nil {
		return "", invalidReport("%s must be a string", key)
	}
	if required && s == "" {
		return "", invalidReport("%s must not be empty", key)
	}
	return s, nil
}

func isNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func invalidReport(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidReport, fmt.Sprintf(format, args...))
}
