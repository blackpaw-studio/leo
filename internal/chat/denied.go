package chat

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"
)

// bashTool is the tool whose input's description field is commentary, not
// part of what runs.
const bashTool = "Bash"

// CanonicalToolInput renders a tool call's input as the one string a denied
// action is matched by: the JSON object with keys sorted, no insignificant
// whitespace, HTML characters unescaped, and integer-valued numbers written
// as integers. Every other field is part of the key, so a retry that differs
// in any argument (a sandbox flag, a timeout, one space in a command) is a
// different action. A Bash call's description is the one field dropped: it
// describes the command and changes nothing it does.
//
// The card and the grant match both use this string, computed once from the
// same input, so what the user approves is what is later allowed.
func CanonicalToolInput(tool string, raw json.RawMessage) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", fmt.Errorf("decoding tool input: %w", err)
	}
	if dec.More() {
		return "", errors.New("decoding tool input: trailing data")
	}
	fields, ok := v.(map[string]any)
	if !ok {
		return "", errors.New("tool input is not a JSON object")
	}
	if tool == bashTool {
		delete(fields, "description")
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(normalizeNumbers(fields)); err != nil {
		return "", fmt.Errorf("encoding tool input: %w", err)
	}
	return strings.TrimSuffix(out.String(), "\n"), nil
}

// normalizeNumbers rewrites integer-valued numbers (5, 5.0, 5e0) as the same
// integer, throughout v. Any other number keeps its literal text, so two
// numbers are only ever merged when they are exactly equal.
func normalizeNumbers(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = normalizeNumbers(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = normalizeNumbers(e)
		}
		return out
	case json.Number:
		if r, ok := new(big.Rat).SetString(x.String()); ok && r.IsInt() {
			return json.Number(r.Num().String())
		}
		return x
	}
	return v
}

// DeniedActionTTL is how long a denied-action card waits to be answered, and
// how long an approval stays valid once given.
const DeniedActionTTL = 30 * time.Minute

// maxDeniedReasonRunes caps the classifier's reason shown on a card.
const maxDeniedReasonRunes = 1000

// deniedInput is a denied-action card's answer control.
var deniedInput = Input{Type: InputButtons, Options: []Option{{Value: "allow", Label: "Approve"}, {Value: "deny", Label: "Deny"}}}

// deniedActions is the daemon's memory of denied actions: the cards still
// open, and the one-shot grants that approving them made. Both live in
// memory only: a restart drops every grant. The key is agent, tool and the
// canonical input, so a grant never reaches another agent, tool or input.
type deniedActions struct {
	mu      sync.Mutex
	pending map[string]string // key -> id of the card that is open for it
	grants  map[string]deniedGrant
}

type deniedGrant struct {
	cardID  string
	expires time.Time
}

func newDeniedActions() *deniedActions {
	return &deniedActions{pending: map[string]string{}, grants: map[string]deniedGrant{}}
}

// deniedKey is the identity of a denied action. The NUL separators cannot
// occur in an agent name or tool name, so no two triples share a key.
func deniedKey(agent, tool, canonical string) string {
	return agent + "\x00" + tool + "\x00" + canonical
}

// OfferDeniedAction posts a card for a tool call the auto-mode classifier
// denied, unless a card for the same agent, tool and input is already open.
// The card shows the whole canonical input: what is approved is exactly what
// a later call must match, so an input that cannot be shown whole is never
// offered.
func (s *Service) OfferDeniedAction(agent string, ev HookEvent) {
	if !s.approveDeniedActions() || ev.ToolName == "" {
		return
	}
	canonical, err := CanonicalToolInput(ev.ToolName, ev.ToolInput)
	if err != nil {
		s.opts.Logf("chat: not offering a denied %s of %s: %v", ev.ToolName, agent, err)
		return
	}
	if len(canonical) > MaxTextBytes/2 {
		s.opts.Logf("chat: not offering a denied %s of %s: input too large to show in full", ev.ToolName, agent)
		return
	}
	key := deniedKey(agent, ev.ToolName, canonical)
	s.offerMu.Lock()
	defer s.offerMu.Unlock()
	if s.denied.hasOpenCard(key, s.opts.Store) {
		return
	}
	reason := clipRunes(strings.TrimSpace(ev.Reason), maxDeniedReasonRunes)
	m, err := s.insert(Message{
		Agent: agent, Direction: DirectionOut, Kind: KindPermission, State: StateOpen,
		Text:       deniedCardText(ev, canonical, reason),
		Input:      &deniedInput,
		Permission: &Permission{Tool: ev.ToolName, Summary: canonical, Denied: true, Reason: reason, input: json.RawMessage(canonical)},
	}, nil, nil, nil)
	if err != nil {
		s.opts.Logf("chat: storing the denied-action card for %s: %v", agent, err)
		return
	}
	s.denied.setPending(key, m.ID)
	s.publish(EventMessage, messageEvent(m))
	s.expireCardAfter(m.ID, DeniedActionTTL)
}

func (s *Service) approveDeniedActions() bool {
	if s.opts.Config == nil {
		return false
	}
	cfg, err := s.opts.Config()
	return err == nil && cfg.ChatApproveDeniedActions()
}

func deniedCardText(ev HookEvent, canonical, reason string) string {
	var b strings.Builder
	b.WriteString("Auto mode blocked " + ev.ToolName)
	if ev.AgentID != "" {
		b.WriteString(" (from a subagent)")
	}
	b.WriteString(": " + canonical)
	if reason != "" {
		b.WriteString("\nReason: " + reason)
	}
	return b.String()
}

// hasOpenCard reports whether the card recorded for key is still open. A
// card settled some other way (expired, answered in the terminal) no longer
// counts, so the denial is offered afresh.
func (d *deniedActions) hasOpenCard(key string, store *Store) bool {
	d.mu.Lock()
	id, ok := d.pending[key]
	d.mu.Unlock()
	if !ok {
		return false
	}
	m, err := store.Message(id)
	return err == nil && m.State == StateOpen
}

func (d *deniedActions) setPending(key, cardID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pending[key] = cardID
}

// expireCardAfter expires card id if it is still open after ttl. It ends
// early at shutdown, when Recover expires every open card of the next start.
func (s *Service) expireCardAfter(id string, ttl time.Duration) {
	timer := s.opts.After(ttl)
	s.active.Add(1)
	go func() {
		defer s.active.Done()
		select {
		case <-timer:
		case <-s.ctx.Done():
			return
		}
		ok, err := s.opts.Store.Transition(id, []string{StateOpen}, StateExpired, nil)
		if err != nil {
			s.opts.Logf("chat: expiring %s: %v", id, err)
			return
		}
		if ok {
			s.publishUpdated(id, ChangeState)
		}
	}()
}

func isDeniedCard(m Message) bool {
	return m.Kind == KindPermission && m.Permission != nil && m.Permission.Denied
}

// settleDeniedCard acts on the operator's answer to a denied-action card
// that has just been moved to answered. Approve records the one-shot grant
// first, so it exists before the agent can retry; both answers then tell the
// agent as a user turn. A card whose answer lost the race to expiry never
// reaches here, as the transition to answered fails.
func (s *Service) settleDeniedCard(card Message, approved bool) {
	key := deniedKey(card.Agent, card.Permission.Tool, string(card.Permission.input))
	s.denied.clearPending(key, card.ID)
	text := "Denied: " + card.Permission.Tool + " " + card.Permission.Summary + "."
	if approved {
		s.denied.grant(key, card.ID, s.opts.Now().Add(DeniedActionTTL))
		s.expireGrantAfter(key, card.ID, DeniedActionTTL)
		text = "Approved: " + card.Permission.Tool + " " + card.Permission.Summary + ". Run it again now, exactly as written."
	}
	reply, err := s.insert(Message{Agent: card.Agent, Direction: DirectionIn, Kind: KindText, Text: text, State: StatePending}, nil, nil, nil)
	if err != nil {
		s.opts.Logf("chat: storing the answer to denied-action card %s: %v", card.ID, err)
		return
	}
	stored, err := s.opts.Store.Message(reply.ID)
	if err != nil {
		s.opts.Logf("chat: reading the answer to denied-action card %s: %v", card.ID, err)
		return
	}
	s.publish(EventMessage, messageEvent(stored))
	s.queues.enqueue(card.Agent, func() { s.deliver(stored) })
}

func (d *deniedActions) clearPending(key, cardID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pending[key] == cardID {
		delete(d.pending, key)
	}
}

func (d *deniedActions) grant(key, cardID string, expires time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.grants[key] = deniedGrant{cardID: cardID, expires: expires}
}

// expireGrantAfter, once ttl has passed, drops the grant of card cardID if it
// is still unspent and closes the card as expired. A later grant for the same
// key is another card's and is left alone.
func (s *Service) expireGrantAfter(key, cardID string, ttl time.Duration) {
	timer := s.opts.After(ttl)
	s.active.Add(1)
	go func() {
		defer s.active.Done()
		select {
		case <-timer:
		case <-s.ctx.Done():
			return
		}
		if s.denied.dropIfExpired(key, cardID, s.opts.Now()) {
			s.closeDeniedCard(cardID, ClosedExpired)
		}
	}()
}

// dropIfExpired deletes cardID's grant for key if it has lapsed at now.
func (d *deniedActions) dropIfExpired(key, cardID string, now time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	g, ok := d.grants[key]
	if !ok || g.cardID != cardID || now.Before(g.expires) {
		return false
	}
	delete(d.grants, key)
	return true
}

// closeDeniedCard marks an answered denied-action card closed with reason.
func (s *Service) closeDeniedCard(cardID, reason string) {
	ok, err := s.opts.Store.CloseAnswered(cardID, reason)
	if err != nil {
		s.opts.Logf("chat: closing denied-action card %s: %v", cardID, err)
		return
	}
	if ok {
		s.publishUpdated(cardID, ChangeState)
	}
}

// ConsumeDeniedGrant reports whether a live grant exactly matches agent's
// call of tool with input, and spends it: one grant allows one call, however
// many ask at once. Anything else is false: no grant, another agent, tool or
// input, an input that cannot be read, or a grant past its window (which it
// also drops, closing its card as expired). It never errors: the only safe
// answer to doubt is no.
func (s *Service) ConsumeDeniedGrant(agent, tool string, input json.RawMessage) bool {
	if s.enter() != nil {
		return false
	}
	defer s.leave()
	if !s.approveDeniedActions() {
		return false
	}
	canonical, err := CanonicalToolInput(tool, input)
	if err != nil {
		return false
	}
	cardID, outcome := s.denied.consume(deniedKey(agent, tool, canonical), s.opts.Now())
	switch outcome {
	case grantSpent:
		s.closeDeniedCard(cardID, ClosedUsed)
		return true
	case grantLapsed:
		s.closeDeniedCard(cardID, ClosedExpired)
	}
	return false
}

type grantOutcome int

const (
	grantNone grantOutcome = iota
	grantSpent
	grantLapsed
)

// consume looks key's grant up, checks its window and removes it, as one
// step under the lock: of any number of concurrent calls exactly one can see
// the grant.
func (d *deniedActions) consume(key string, now time.Time) (cardID string, outcome grantOutcome) {
	d.mu.Lock()
	defer d.mu.Unlock()
	g, ok := d.grants[key]
	if !ok {
		return "", grantNone
	}
	delete(d.grants, key)
	if !now.Before(g.expires) {
		return g.cardID, grantLapsed
	}
	return g.cardID, grantSpent
}
