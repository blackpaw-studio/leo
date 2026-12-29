package chat

// Capture by reference: a harness that records the id each prompt was
// delivered under reports its finished turns here, in place of a Stop hook and
// a transcript.

import (
	"errors"
	"math"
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
	// TurnCompleted closes a turn that completed; an interrupted or failed one
	// has none.
	TurnCompleted
)

// TurnItem is one capture-relevant item of a finished turn.
type TurnItem struct {
	Kind TurnItemKind
	Text string
	// ClientID is the id a prompt was delivered under, "" for a typed or
	// pasted one.
	ClientID string
	Tool     string
}

const (
	// turnCaptureExpiry is how long a capture no turn has named waits before
	// it is dropped.
	turnCaptureExpiry = 24 * time.Hour
	neverExpire       = time.Duration(math.MaxInt64)
	// peerRefPrefix opens the client id of another agent's message.
	peerRefPrefix = "agent-"
)

// turnEntries converts items to capture entries. ends holds, for each
// completed turn, the number of entries up to its end.
func turnEntries(items []TurnItem) (entries []TranscriptEntry, ends []int) {
	for _, it := range items {
		switch it.Kind {
		case TurnUserMessage:
			entries = append(entries, promptEntry(it))
		case TurnAgentMessage:
			entries = append(entries, TranscriptEntry{kind: entryAssistant, text: it.Text})
		case TurnToolCall:
			if isChatPost(it.Tool) {
				entries = append(entries, TranscriptEntry{kind: entryAssistant, chatPost: true})
			}
		case TurnCompleted:
			ends = append(ends, len(entries))
		}
	}
	return entries, ends
}

// promptEntry classifies a prompt. A peer's message folds into the running
// turn, as it does in a claude agent; so does a chat prompt sent without an id,
// which was pasted and so has no capture to own a reply with.
func promptEntry(it TurnItem) TranscriptEntry {
	kind := entryPrompt
	if strings.HasPrefix(it.ClientID, peerRefPrefix) || (it.ClientID == "" && isChatPrompt(it.Text)) {
		kind = entryInjected
	}
	return TranscriptEntry{kind: kind, text: it.Text, ref: it.ClientID}
}

// OnTurns settles agent's pending captures against its finished turns, oldest
// first. Each completed turn ends with a TurnCompleted item, and last is the
// newest turn's final answer. Call it only when the newest finished turn
// completed. Reading the same turns again is harmless.
func (s *Service) OnTurns(agent string, items []TurnItem, last string) {
	if err := s.enter(); err != nil {
		s.opts.Logf("chat: turns of %s ignored, captures left pending: %v", agent, err)
		return
	}
	defer s.leave()
	entries, ends := turnEntries(items)
	s.confirmArrived(agent, entries)
	// Each earlier completed turn settles what a Stop at its end would have.
	for _, end := range ends {
		if end < len(entries) {
			s.settleByRef(agent, entries[:end], "", neverExpire)
		}
	}
	s.settleByRef(agent, entries, last, turnCaptureExpiry)
}

// settleByRef settles the captures whose delivery ref is among entries, and
// drops those still unnamed after window.
func (s *Service) settleByRef(agent string, entries []TranscriptEntry, last string, window time.Duration) {
	captures, err := s.opts.Store.Captures(agent)
	if err != nil {
		s.opts.Logf("chat: reading captures of %s: %v", agent, err)
		return
	}
	m := matchPrompts(captures, func(c Capture, claimed map[int]bool) int {
		return findRef(entries, deliveryRef(c.MessageID), claimed)
	})
	outcomes := decideCaptures(entries, captures, m, last, s.opts.Now(), window)
	if window == neverExpire { // the final pass reports what stays pending
		outcomes = slices.DeleteFunc(outcomes, func(o CaptureOutcome) bool { return o.Action == CaptureKeep })
	}
	s.settleCaptures(agent, outcomes)
}

// findRef returns the index of the unclaimed prompt delivered under ref, or -1.
func findRef(entries []TranscriptEntry, ref string, claimed map[int]bool) int {
	for i, e := range entries {
		if !claimed[i] && e.kind == entryPrompt && e.ref == ref {
			return i
		}
	}
	return -1
}

// confirmArrived marks delivered the messages whose prompt is in agent's
// turns: a delivery reported unknown, or still in flight, did arrive.
func (s *Service) confirmArrived(agent string, entries []TranscriptEntry) {
	for _, e := range entries {
		id, ok := strings.CutPrefix(e.ref, deliveryRefPrefix)
		if !ok {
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
