package push

import (
	"context"
	"io"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/blackpaw-studio/leo/internal/chat"
	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/observe"
)

const defaultQueueSize = 64

// DefaultPermissionWait is how long the daemon lets a permission alert
// wait for its Leo Chat message (see WithPermissionWait): both come from
// hooks Claude runs moments apart.
const DefaultPermissionWait = 3 * time.Second

// Notifier is an observe.Publisher decorator: it forwards every event to
// next, and on each agent's attention transition into a needs-you state
// queues an Alert for its Sender. The queue is bounded and Publish never
// waits on it, so a slow or dead relay cannot stall the attention path; an
// alert that finds the queue full is dropped.
type Notifier struct {
	next   observe.Publisher
	sender Sender
	now    func() time.Time
	queue  chan Alert
	// allow decides, per needs-you transition, whether to queue an alert.
	// Nil sends every one.
	allow func(agent, state string) bool
	// presenceHeld reports whether a client at the keyboard is showing alerts
	// itself, in which case every alert is dropped. Nil never holds.
	presenceHeld func() bool
	logger       *log.Logger

	mu   sync.Mutex
	last map[string]observe.AttentionState
	// previews holds each agent's latest turn preview until the finished
	// transition it precedes consumes it. The bridge feed publishes the
	// turn_completed event before advancing attention to finished.
	previews map[string]string
	// openPermissions holds each agent's open Leo Chat permission message,
	// whose id rides that agent's permission attention alert.
	openPermissions map[string]string
	// openQuestions holds each agent's open questions card (an
	// AskUserQuestion in Leo Chat). Its chat push is the one push for the
	// question, so the agent's needs_input alert for it is dropped.
	openQuestions map[string]string

	// permissionWait is how long a permission alert that finds no open
	// permission message waits for one (0: it never waits). The attention
	// event and the chat message come from different hooks, in either
	// order.
	permissionWait time.Duration
	// afterFunc runs f after d, returning its stop (time.AfterFunc).
	afterFunc func(d time.Duration, f func()) (stop func() bool)
	// held holds each agent's permission alert while it waits; holds
	// numbers them.
	held  map[string]heldAlert
	holds uint64
}

// heldAlert is a permission or question alert waiting for its chat message.
// A question alert never takes a permission message's id.
type heldAlert struct {
	alert    Alert
	stop     func() bool
	n        uint64
	question bool
}

// NotifierOption configures a Notifier.
type NotifierOption func(*Notifier)

// WithQueueSize bounds the pending-alert queue.
func WithQueueSize(n int) NotifierOption {
	return func(nt *Notifier) {
		if n > 0 {
			nt.queue = make(chan Alert, n)
		}
	}
}

// WithNotifierClock sets the clock stamping each alert.
func WithNotifierClock(now func() time.Time) NotifierOption {
	return func(nt *Notifier) { nt.now = now }
}

// WithPolicy sets the filter consulted on each needs-you transition with the
// agent name and attention state; the alert is queued only when it returns
// true. It runs on the publisher's goroutine, so it must be quick and safe
// for concurrent use. Without a policy every needs-you state sends.
func WithPolicy(allow func(agent, state string) bool) NotifierOption {
	return func(nt *Notifier) { nt.allow = allow }
}

// WithPresenceHold drops (never queues) every alert while held reports true:
// a Mac with presence shows them itself, so the phone stays quiet. It runs
// under the notifier's lock on every send, so it must be quick and safe for
// concurrent use. State tracking is unaffected, so behavior after the hold
// ends is as if it never happened.
func WithPresenceHold(held func() bool) NotifierOption {
	return func(nt *Notifier) { nt.presenceHeld = held }
}

// WithNotifierLogger sets the logger for dropped-alert lines. It receives
// only agent names and alert kinds.
func WithNotifierLogger(l *log.Logger) NotifierOption {
	return func(nt *Notifier) {
		if l != nil {
			nt.logger = l
		}
	}
}

// WithPermissionWait lets a permission alert wait up to d for the Leo Chat
// permission message it is about, whose id it then carries: the agent's
// attention event can arrive before the PermissionRequest hook posts it.
// Past d it is sent without one.
func WithPermissionWait(d time.Duration) NotifierOption {
	return func(nt *Notifier) { nt.permissionWait = d }
}

// NewNotifier wraps next (nil forwards nowhere) and delivers through sender
// once Start has run.
func NewNotifier(next observe.Publisher, sender Sender, opts ...NotifierOption) *Notifier {
	n := &Notifier{
		next:   next,
		sender: sender,
		now:    time.Now,
		queue:  make(chan Alert, defaultQueueSize),
		last:   make(map[string]observe.AttentionState),
		logger: log.New(io.Discard, "", 0),

		previews:        make(map[string]string),
		openPermissions: make(map[string]string),
		openQuestions:   make(map[string]string),
		held:            make(map[string]heldAlert),
		afterFunc: func(d time.Duration, f func()) func() bool {
			return time.AfterFunc(d, f).Stop
		},
	}
	for _, opt := range opts {
		opt(n)
	}
	return n
}

// Start runs the delivery worker until ctx ends. Alerts are delivered one
// at a time, in order.
func (n *Notifier) Start(ctx context.Context) {
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case a := <-n.queue:
				n.sender.Send(ctx, a)
			}
		}
	}()
}

// Publish forwards ev, then inspects it for an attention transition.
func (n *Notifier) Publish(ev observe.Event) {
	if n.next != nil {
		n.next.Publish(ev)
	}
	switch p := ev.Payload.(type) {
	case *observe.AgentActivityPayload:
		if p.Attention != nil {
			n.observe(p.Agent, *p.Attention)
		}
	case *observe.AgentTurnCompletedPayload:
		n.mu.Lock()
		n.previews[p.Agent] = p.Preview
		n.mu.Unlock()
	case *observe.AgentStoppedPayload:
		n.mu.Lock()
		delete(n.last, p.Agent)
		delete(n.previews, p.Agent)
		delete(n.openPermissions, p.Agent)
		delete(n.openQuestions, p.Agent)
		if h, ok := n.held[p.Agent]; ok {
			h.stop()
			delete(n.held, p.Agent)
		}
		n.mu.Unlock()
	case *chat.MessagePayload:
		n.trackPermission(p.Message)
		n.trackQuestions(p.Message)
		n.chatMessage(p.Message)
	case *chat.UpdatedPayload:
		n.trackPermission(p.Message)
		n.trackQuestions(p.Message)
	}
}

// isQuestionsCard reports whether m is an AskUserQuestion questions card.
func isQuestionsCard(m chat.Message) bool {
	return m.Kind == chat.KindAsk && m.Input != nil && m.Input.Type == chat.InputQuestions
}

// trackQuestions keeps openQuestions current with a questions card's state.
// An alert held for the agent's own needs_input for the same question is
// dropped when the card opens: the card's chat push replaces it.
func (n *Notifier) trackQuestions(m chat.Message) {
	if !isQuestionsCard(m) {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	switch {
	case m.State == chat.StateOpen:
		n.openQuestions[m.Agent] = m.ID
		if h, ok := n.held[m.Agent]; ok {
			h.stop()
			delete(n.held, m.Agent)
		}
	case n.openQuestions[m.Agent] == m.ID:
		delete(n.openQuestions, m.Agent)
	}
}

// trackPermission keeps openPermissions current with a permission
// message's state.
func (n *Notifier) trackPermission(m chat.Message) {
	if m.Kind != chat.KindPermission {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	switch {
	case m.State == chat.StateOpen:
		n.openPermissions[m.Agent] = m.ID
		// Whoever removes a held alert sends it: here, or its timer.
		if h, ok := n.held[m.Agent]; ok && !h.question {
			h.stop()
			delete(n.held, m.Agent)
			h.alert.MessageID, h.alert.MessageKind = m.ID, chat.KindPermission
			n.enqueue(h.alert)
		}
	case n.openPermissions[m.Agent] == m.ID:
		delete(n.openPermissions, m.Agent)
	}
}

// holdLocked keeps agent's permission or question alert a until its chat
// message opens or permissionWait passes, whichever is first. Caller holds
// n.mu.
func (n *Notifier) holdLocked(agent string, a Alert, question bool) {
	if h, ok := n.held[agent]; ok {
		// An earlier prompt's alert still waiting goes now, without an id.
		h.stop()
		n.enqueue(h.alert)
	}
	n.holds++
	seq := n.holds
	stop := n.afterFunc(n.permissionWait, func() {
		n.mu.Lock()
		h, ok := n.held[agent]
		mine := ok && h.n == seq
		if mine {
			delete(n.held, agent)
		}
		n.mu.Unlock()
		if mine {
			n.enqueue(a)
		}
	})
	n.held[agent] = heldAlert{alert: a, stop: stop, n: seq, question: question}
}

// chatMessage queues a chat push for an agent's outbound message. Permission
// prompts push through attention (with their message id) and system notes
// not at all, so each event has one push source.
func (n *Notifier) chatMessage(m chat.Message) {
	if m.Direction != chat.DirectionOut || m.Kind == chat.KindPermission || m.Kind == chat.KindSystem {
		return
	}
	if n.allow != nil && !n.allow(m.Agent, config.PushStateChat) {
		return
	}
	body := chatBody(m)
	// A client's post names the client, so the sender shows before an app
	// renders the message's own sender field.
	if name, ok := strings.CutPrefix(m.Sender, chat.SenderClientPrefix); ok {
		body = name + ": " + body
	}
	a := Alert{Agent: m.Agent, Kind: config.PushStateChat, Title: m.Agent, Body: body, At: n.now(), MessageID: m.ID, MessageKind: m.Kind}
	if m.Input != nil {
		a.InputType = m.Input.Type
		// Only buttons can be answered from a notification action.
		if m.Input.Type == chat.InputButtons {
			for _, o := range m.Input.Options {
				a.Options = append(a.Options, Option{Value: o.Value, Label: o.Label})
			}
		}
	}
	n.enqueue(a)
}

// chatBody is a chat message's text, or its file names when it has none.
func chatBody(m chat.Message) string {
	if m.Text != "" {
		return m.Text
	}
	names := make([]string, 0, len(m.Attachments))
	for _, a := range m.Attachments {
		names = append(names, a.Filename)
	}
	return strings.Join(names, ", ")
}

// enqueue queues a without ever blocking the publisher. It is the one choke
// point every send passes through, so the presence hold sits here.
func (n *Notifier) enqueue(a Alert) {
	if n.presenceHeld != nil && n.presenceHeld() {
		n.logger.Printf("push held: presence live (%s, %s)", a.Agent, a.Kind)
		return
	}
	select {
	case n.queue <- a:
	default: // queue full: shed the alert rather than block the publisher
	}
}

// observe records agent's state and queues an alert when it newly entered a
// needs-you state.
func (n *Notifier) observe(agent string, att observe.AgentAttention) {
	n.mu.Lock()
	prev, seen := n.last[agent]
	n.last[agent] = att.State
	if seen && prev == att.State {
		n.mu.Unlock()
		return
	}
	// A preview belongs to one turn: leaving finished drops any that arrived
	// late, and a finished transition consumes it whether or not it alerts.
	preview := att.Preview
	if att.State == observe.AttentionFinished {
		if preview == "" {
			preview = n.previews[agent]
		}
		delete(n.previews, agent)
	} else {
		delete(n.previews, agent)
	}
	// A classic agent's permission_prompt hook reports no reason; any other
	// reason (a question) is not the permission prompt. Either may be the
	// agent's alert for an AskUserQuestion, which a questions card replaces.
	isPermission := att.State == observe.AttentionNeedsInput && (att.Reason == nil || att.Reason.Kind == observe.AttentionReasonPermission)
	isQuestion := att.State == observe.AttentionNeedsInput && att.Reason != nil && att.Reason.Kind == observe.AttentionReasonQuestion
	n.mu.Unlock()
	title, ok := needsYouTitle(att)
	if !ok {
		return
	}
	if !n.allowed(agent, att) {
		return
	}
	a := Alert{Agent: agent, Kind: string(att.State), Title: title, Body: alertBody(att, preview), At: n.now()}
	if !isPermission && !isQuestion {
		n.enqueue(a)
		return
	}
	// The open message is read under the same lock trackPermission and
	// trackQuestions record it under, so the message opening now either is
	// seen here or finds the alert held.
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.openQuestions[agent] != "" {
		return // the questions card's chat push is the one push
	}
	if isQuestion {
		if n.permissionWait > 0 {
			n.holdLocked(agent, a, true)
			return
		}
		n.enqueue(a)
		return
	}
	if id := n.openPermissions[agent]; id != "" || n.permissionWait <= 0 {
		if id != "" {
			a.MessageID, a.MessageKind = id, chat.KindPermission
		}
		n.enqueue(a)
		return
	}
	n.holdLocked(agent, a, false)
}

// allowed applies the push policy to a needs-you transition. A failed turn
// notified as "finished" before it became errored, so it stays on while
// either switch is: turning errored off alone must not silence it.
func (n *Notifier) allowed(agent string, att observe.AgentAttention) bool {
	if n.allow == nil {
		return true
	}
	if n.allow(agent, string(att.State)) {
		return true
	}
	return att.TurnFailed() && n.allow(agent, string(observe.AttentionFinished))
}

// needsYouTitle is the human summary for a needs-you state; ok=false for
// every other state.
func needsYouTitle(att observe.AgentAttention) (string, bool) {
	switch att.State {
	case observe.AttentionNeedsInput:
		return needsInputTitle(att.Reason), true
	case observe.AttentionFinished:
		return "Finished", true
	case observe.AttentionErrored:
		return "Hit an error", true
	}
	return "", false
}

// alertBody is what needs attention, shown under the title: the reason's
// detail (question text, command, path) for needs_input and errored, the
// turn's preview for finished, and the error summary for a failed turn.
// Empty means a title-only push.
func alertBody(att observe.AgentAttention, preview string) string {
	if att.State == observe.AttentionFinished {
		return preview
	}
	if att.Reason != nil {
		return att.Reason.Detail
	}
	if att.TurnFailed() {
		return att.Preview
	}
	return ""
}

func needsInputTitle(r *observe.AttentionReason) string {
	if r == nil {
		return "Waiting for your input"
	}
	var title string
	switch r.Kind {
	case observe.AttentionReasonPermission:
		title = "Needs permission"
	case observe.AttentionReasonQuestion:
		title = "Has a question"
	case observe.AttentionReasonElicitation:
		title = "Needs your input"
	default:
		return "Waiting for your input"
	}
	if r.Tool != "" {
		title += ": " + r.Tool
	}
	return title
}
