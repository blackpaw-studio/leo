package codexapp

// Item types leo reads.
const itemUserMessage = "userMessage"

// Item is what leo reads of one thread item.
type Item struct {
	Type     string `json:"type"`
	ClientID string `json:"clientId,omitempty"` // userMessage
}
