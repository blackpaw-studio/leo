package codexapp

import (
	"encoding/json"
	"slices"
	"strings"
)

// Item types and phases leo reads; codex has many others.
const (
	ItemUserMessage  = "userMessage"
	ItemAgentMessage = "agentMessage"
	ItemMCPToolCall  = "mcpToolCall"
	// PhaseFinalAnswer marks the agent message that answers the turn.
	PhaseFinalAnswer = "final_answer"
)

// TurnStatus is where a turn stands.
type TurnStatus string

// The statuses codex reports.
const (
	TurnCompleted   TurnStatus = "completed"
	TurnInterrupted TurnStatus = "interrupted"
	TurnFailed      TurnStatus = "failed"
	TurnInProgress  TurnStatus = "inProgress"
)

// ThreadTurns is one read of a thread's recent turns, oldest first.
type ThreadTurns struct {
	Thread string
	Turns  []Turn
}

// Turn is what leo reads of one turn. Times are unix seconds, 0 if unset.
// Treat it as read-only: every receiver shares the Items.
type Turn struct {
	ID          string     `json:"id"`
	Status      TurnStatus `json:"status"`
	Items       []Item     `json:"items"`
	StartedAt   int64      `json:"startedAt"`
	CompletedAt int64      `json:"completedAt"`
}

// Item is what leo reads of one thread item; which fields are set depends on
// Type.
type Item struct {
	Type     string `json:"type"`
	ID       string `json:"id"`
	ClientID string `json:"clientId,omitempty"` // userMessage: Send's id
	Text     string `json:"text,omitempty"`     // agentMessage
	Phase    string `json:"phase,omitempty"`    // agentMessage
	Server   string `json:"server,omitempty"`   // mcpToolCall
	Tool     string `json:"tool,omitempty"`     // mcpToolCall
	Status   string `json:"status,omitempty"`   // tool calls
	// Content's shape depends on Type; see UserText.
	Content       json.RawMessage `json:"content,omitempty"`
	StartedAtMs   int64           `json:"startedAtMs,omitempty"`
	CompletedAtMs int64           `json:"completedAtMs,omitempty"`
}

// UserText is the text of a userMessage, its parts joined by newlines. It is
// "" for other items.
func (i Item) UserText() string {
	if i.Type != ItemUserMessage {
		return ""
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(i.Content, &parts); err != nil {
		return ""
	}
	var texts []string
	for _, p := range parts {
		if p.Type == "text" {
			texts = append(texts, p.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// Finished reports that the turn has ended, however it ended.
func (t Turn) Finished() bool {
	return t.Status == TurnCompleted || t.Status == TurnInterrupted || t.Status == TurnFailed
}

// FinalText is the turn's reply: its last final_answer message, or else its
// last assistant message.
func (t Turn) FinalText() string {
	last := ""
	for _, item := range slices.Backward(t.Items) {
		if item.Type != ItemAgentMessage {
			continue
		}
		if item.Phase == PhaseFinalAnswer {
			return item.Text
		}
		if last == "" {
			last = item.Text
		}
	}
	return last
}

// Has reports whether the message sent with clientID is part of the turn.
func (t Turn) Has(clientID string) bool {
	return slices.ContainsFunc(t.Items, func(i Item) bool {
		return i.Type == ItemUserMessage && i.ClientID == clientID
	})
}

// OpenedBy reports whether that message started the turn, rather than steering
// it: it is the turn's first user message.
func (t Turn) OpenedBy(clientID string) bool {
	first := slices.IndexFunc(t.Items, func(i Item) bool { return i.Type == ItemUserMessage })
	return first >= 0 && t.Items[first].ClientID == clientID
}
