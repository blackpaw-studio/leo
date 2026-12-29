package chat

// Capture by reference: a harness that records the id each prompt was
// delivered under reports its finished turns here, in place of a Stop hook and
// a transcript. Turns have explicit boundaries, so a reply comes only from the
// turn its prompt is in.

import (
	"errors"
	"slices"
	"strings"
	"time"
)

// TurnItemKind says what a TurnItem is.
type TurnItemKind int

const (
	// TurnUserMessage is a prompt: Text, and the ClientID it was sent under.
	TurnUserMessage TurnItemKind = iota + 1
	// TurnAgentMessage is something the agent said: Text.
	TurnAgentMessage
	// TurnToolCall is a tool the agent called: Tool.
	TurnToolCall
	// TurnEnded closes every finished turn: Completed, or interrupted or
	// failed. Items after the last one belong to no finished turn.
	TurnEnded
)

// TurnItem is one capture-relevant item of a finished turn.
type TurnItem struct {
	Kind TurnItemKind
	Text string
	// ClientID is the id a prompt was delivered under, "" for a typed or
	// pasted one.
	ClientID string
	Tool     string
	// Completed is a TurnEnded's status.
	Completed bool
}

// turnCaptureExpiry is how long a capture no turn has named waits before it is
// dropped.
const turnCaptureExpiry = 24 * time.Hour

const reasonNoLaterTurn = "its turn was cut short and none has completed since"

type turn struct {
	items     []TurnItem
	completed bool
}

func splitTurns(items []TurnItem) []turn {
	var turns []turn
	start := 0
	for i, it := range items {
		if it.Kind == TurnEnded {
			turns = append(turns, turn{items: items[start:i], completed: it.Completed})
			start = i + 1
		}
	}
	return turns
}

// OnTurns settles agent's pending captures against its finished turns, oldest
// first, each closed by a TurnEnded item. last is the newest turn's final
// answer. Call it only when the newest finished turn completed. Reading the
// same turns again is harmless.
func (s *Service) OnTurns(agent string, items []TurnItem, last string) {
	if err := s.enter(); err != nil {
		s.opts.Logf("chat: turns of %s ignored, captures left pending: %v", agent, err)
		return
	}
	defer s.leave()
	s.confirmArrived(agent, items)
	captures, err := s.opts.Store.Captures(agent)
	if err != nil {
		s.opts.Logf("chat: reading captures of %s: %v", agent, err)
		return
	}
	s.settleCaptures(agent, resolveTurns(splitTurns(items), captures, last, s.opts.Now()))
}

// resolveTurns decides each capture from the turn its prompt is in. As at a
// Stop hook, a later chat delivery owns the reply, a leo_chat_post suppresses
// it, and a turn cut short posts what was said once a later turn completed.
// Prompts steered into a turn fold into it; every new turn supersedes.
func resolveTurns(turns []turn, captures []Capture, last string, now time.Time) []CaptureOutcome {
	pending := make(map[string]bool, len(captures))
	for _, c := range captures {
		pending[deliveryRef(c.MessageID)] = true
	}
	out := make([]CaptureOutcome, len(captures))
	for i, c := range captures {
		out[i] = resolveInTurns(turns, c, pending, last, now)
	}
	return out
}

func resolveInTurns(turns []turn, c Capture, pending map[string]bool, last string, now time.Time) CaptureOutcome {
	ti, i := findDelivery(turns, deliveryRef(c.MessageID))
	if ti < 0 {
		if now.Sub(c.DeliveredAt) < turnCaptureExpiry {
			return CaptureOutcome{Capture: c, Action: CaptureKeep, Reason: reasonNotYet}
		}
		return CaptureOutcome{Capture: c, Action: CaptureDrop, Reason: reasonExpired}
	}
	t, later := turns[ti], turns[ti+1:]
	if !t.completed && !slices.ContainsFunc(later, func(t turn) bool { return t.completed }) {
		return CaptureOutcome{Capture: c, Action: CaptureKeep, Reason: reasonNoLaterTurn}
	}
	rest := t.items[i+1:]
	// A cut turn's reply is also owned by a chat delivery opening the next one.
	if slices.ContainsFunc(rest, ownsReply) || (!t.completed && len(later[0].items) > 0 && ownsReply(later[0].items[0])) {
		return CaptureOutcome{Capture: c, Action: CaptureDrop, Reason: reasonChatOwns}
	}
	reply, posted, empty := lastSaid(rest), reasonTurnEnd, reasonEmpty
	switch {
	case !t.completed:
		posted, empty = reasonSuperseded, reasonSupersededE
	case len(later) == 0 && strings.TrimSpace(last) != "":
		reply = last
	}
	return replyOutcome(c, reply, chatPosted(t, pending), posted, empty)
}

// findDelivery returns the turn and item of the prompt delivered under ref, or
// -1, -1.
func findDelivery(turns []turn, ref string) (int, int) {
	for ti, t := range turns {
		for i, it := range t.items {
			if it.Kind == TurnUserMessage && it.ClientID == ref {
				return ti, i
			}
		}
	}
	return -1, -1
}

// ownsReply reports whether an item is a chat delivery that takes over the
// reply. A pasted chat prompt has no id and so no capture to own one with.
func ownsReply(it TurnItem) bool {
	return it.Kind == TurnUserMessage && strings.HasPrefix(it.ClientID, deliveryRefPrefix) && !isDuplicateAnswerPrompt(it.Text)
}

func lastSaid(items []TurnItem) string {
	for _, it := range slices.Backward(items) {
		if it.Kind == TurnAgentMessage && strings.TrimSpace(it.Text) != "" {
			return it.Text
		}
	}
	return ""
}

// chatPosted reports whether the agent called leo_chat_post in t after the
// first prompt still awaiting a reply.
func chatPosted(t turn, pending map[string]bool) bool {
	first := slices.IndexFunc(t.items, func(it TurnItem) bool {
		return it.Kind == TurnUserMessage && pending[it.ClientID]
	})
	return first >= 0 && slices.ContainsFunc(t.items[first:], func(it TurnItem) bool {
		return it.Kind == TurnToolCall && isChatPost(it.Tool)
	})
}

// confirmArrived marks delivered the messages whose prompt is in agent's
// turns: a delivery reported unknown, or still in flight, did arrive.
func (s *Service) confirmArrived(agent string, items []TurnItem) {
	for _, it := range items {
		id, ok := strings.CutPrefix(it.ClientID, deliveryRefPrefix)
		if it.Kind != TurnUserMessage || !ok {
			continue
		}
		m, err := s.opts.Store.Message(id)
		if err != nil {
			if !errors.Is(err, ErrNotFound) {
				s.opts.Logf("chat: reading %s named by a turn of %s: %v", id, agent, err)
			}
			continue
		}
		if m.Agent != agent || (m.State != StateFailed && m.State != StatePending) {
			continue
		}
		moved, err := s.opts.Store.Transition(id, []string{StatePending, StateFailed}, StateDelivered, nil)
		if err != nil {
			s.opts.Logf("chat: marking %s delivered: %v", id, err)
			continue
		}
		if moved {
			s.publishUpdated(id, ChangeState)
		}
	}
}
