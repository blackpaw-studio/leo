package chat

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/observe"
)

// Request errors, mapped to HTTP statuses by the web layer.
var (
	ErrInvalid      = errors.New("invalid chat request")
	ErrUnknownAgent = errors.New("unknown agent")
	ErrConflict     = errors.New("message already settled")
	// ErrForbidden: the route the request arrived on may not do this.
	ErrForbidden = errors.New("not allowed on this route")
	// ErrClosed: the daemon is shutting chat down.
	ErrClosed = errors.New("chat is shutting down")
	// ErrDeliveryUnknown: a Deliverer sent the prompt and cannot tell whether
	// it arrived, so it must not be sent again.
	ErrDeliveryUnknown = errors.New("delivery unconfirmed: the message may have arrived")
)

// Limits.
const (
	// MaxTextBytes caps one message's text.
	MaxTextBytes = 256 << 10
	// MaxAttachmentsPerMessage caps the uploads one message carries.
	MaxAttachmentsPerMessage = 10
	// deliverTimeout bounds one delivery, a cold agent start included.
	deliverTimeout = 4 * time.Minute
	// locateTimeout bounds asking a conversation whether a message arrived.
	locateTimeout = time.Minute
	// pruneInterval is how often attachment retention runs.
	pruneInterval = 24 * time.Hour
)

// Notes on messages that did not knowably arrive.
const (
	noteRestarted   = "Not delivered: the daemon restarted first. Send it again."
	noteUnconfirmed = "Delivery unconfirmed: the message may have arrived. Check before sending it again."
)

// Deliverer submits a prompt into an agent as a user turn.
type Deliverer interface {
	// Deliver delivers prompt into agent, starting it first if it is
	// stopped (calling starting before it does). ref is the id a durable
	// (bridge) delivery is queued under, or a codex client message id; see
	// Options.Queued and Options.Locate.
	//
	// captured says the agent's reply is picked up from its conversation, so
	// the message's capture is kept. It counts with a nil error, with
	// ErrDeliveryUnknown, and with an error caused by shutdown when the
	// prompt may have reached the agent.
	Deliver(ctx context.Context, agent, prompt, ref string, starting func()) (captured bool, err error)
}

// Locator asks an agent's conversation about a delivery. Both methods honour
// ctx, which ends at Close.
type Locator interface {
	// Ready blocks until the conversation can be asked, however long the
	// agent takes to start or be adopted: ctx has no deadline. An error means
	// it will not become askable in this daemon (the agent is not coming up, or
	// runs without a socket); it must not block for good on such an agent.
	Ready(ctx context.Context) error
	// Locate reports whether the prompt delivered under ref is in the
	// conversation.
	Locate(ctx context.Context, ref string) (bool, error)
}

// Options are a Service's dependencies.
type Options struct {
	Store   *Store
	Files   Files
	Deliver Deliverer
	// Transcribe turns a voice note into text (Transcriber.Transcribe).
	Transcribe func(ctx context.Context, path string) (string, error)
	Publish    observe.Publisher
	Now        func() time.Time
	IDs        IDSource
	// After is the timer ask and permission waits use (time.After).
	After func(time.Duration) <-chan time.Time
	// Agents lists every known agent, running or stopped.
	Agents func() []AgentRef
	Config func() (*config.Config, error)
	// TaskRun returns the persistent task and run whose turn is running in
	// agent, if any. Nil runs none.
	TaskRun func(agent string) (task, runID string, ok bool)
	// Queued reports whether agent's durable outbox still holds the
	// delivery queued under ref, which its next launch then delivers. Nil
	// holds nothing.
	Queued func(agent, ref string) (bool, error)
	// Locate returns how to ask agent's conversation about a ref. It returns
	// nil (untyped) only for an agent that can never be asked, judged from what
	// it is (harness, options), never from whether it is running or attached
	// yet: Recover calls it before agents are restored, and tells the user to
	// resend a message whose agent gets nil. A nil func asks none.
	Locate func(agent string) Locator
	Logf   func(format string, args ...any)
}

// Service is Leo Chat's daemon side. Methods are safe for concurrent use.
type Service struct {
	opts Options

	queues  *serialQueues
	waiters *waiters
	// denied holds the denied-action cards open and the grants approving
	// them made (denied.go).
	denied *deniedActions
	// offerMu serialises denied-action offers so two denials of one action
	// cannot both post a card.
	offerMu sync.Mutex
	// insertMu is the one point every message is stored through: it takes
	// the message's id and stores it under one lock, so ids increase in
	// store order and a message never lands below a read watermark or a
	// paging cursor a client already took.
	insertMu sync.Mutex
	// marks is each agent's last answered prompt stamp (ResolveCaptures).
	marks *captureMarks
	// rearm wakes the reminder loop when a reminder is added or cancelled.
	rearm chan struct{}

	// ctx ends at Close: it cancels every wait and delivery in flight.
	ctx    context.Context
	cancel context.CancelFunc
	// mu guards closed; active counts the calls admitted before it was set.
	mu     sync.Mutex
	closed bool
	active sync.WaitGroup
}

// NewService builds a Service; zero-valued options take defaults.
func NewService(opts Options) *Service {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.IDs == nil {
		opts.IDs = NewULIDSource(opts.Now, nil)
	}
	if opts.After == nil {
		opts.After = time.After
	}
	if opts.Logf == nil {
		opts.Logf = log.Printf
	}
	if opts.Agents == nil {
		opts.Agents = func() []AgentRef { return nil }
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{opts: opts, queues: newSerialQueues(), waiters: newWaiters(), denied: newDeniedActions(), marks: &captureMarks{m: make(map[string]time.Time)}, rearm: make(chan struct{}, 1), ctx: ctx, cancel: cancel}
}

// enter admits a call unless Close has begun; an admitted call must leave.
func (s *Service) enter() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	s.active.Add(1)
	return nil
}

func (s *Service) leave() { s.active.Done() }

// Recover runs once at daemon start. Permission prompts left open by the
// previous daemon have no hook waiting on them any more, so they expire.
// Open asks outlive the daemon: each gets its waiter back, and its deadline,
// if it has one, re-armed (or applied at once if it has passed). Reminders
// that came due while it was down fire, and the reminder loop starts.
func (s *Service) Recover() error {
	ids, err := s.opts.Store.ExpireOpen(KindPermission)
	if err != nil {
		return err
	}
	for _, id := range ids {
		s.publishUpdated(id, ChangeState)
	}
	// A denied-action grant lived in memory: an approved card whose grant
	// went with the old daemon says so.
	lapsed, err := s.opts.Store.CloseUnusedDeniedGrants(ClosedExpired)
	if err != nil {
		return err
	}
	for _, id := range lapsed {
		s.publishUpdated(id, ChangeState)
	}
	if err := s.recoverAsks(); err != nil {
		return err
	}
	pending, err := s.opts.Store.MessagesInState(StatePending)
	if err != nil {
		return fmt.Errorf("reading undelivered messages: %w", err)
	}
	for _, m := range pending {
		s.recoverPending(m)
	}
	_ = s.fireDue() // failures are logged and stay pending; the loop retries
	if err := s.enter(); err != nil {
		return nil // closing: no loop to start
	}
	go func() {
		defer s.leave()
		s.runSchedules()
	}()
	return nil
}

// recoverAsks gives every open ask a waiter again, and re-arms or applies
// its deadline. It runs inside an admission, so Close cannot start between
// the check and the timers it adds.
func (s *Service) recoverAsks() error {
	if err := s.enter(); err != nil {
		return nil // closing: the next daemon recovers them
	}
	defer s.leave()
	open, err := s.opts.Store.MessagesInState(StateOpen)
	if err != nil {
		return fmt.Errorf("reading open asks: %w", err)
	}
	now := s.opts.Now()
	for _, m := range open {
		switch {
		case m.Kind != KindAsk:
		case m.Input != nil && m.Input.Type == InputQuestions:
			// Its AskUserQuestion hook died with the daemon: the terminal
			// dialog stands, so there is nothing left to answer.
			s.closeAsk(m.ID, ClosedTimeout)
		case m.Deadline.IsZero():
			s.waiters.add(m.ID)
		case !m.Deadline.After(now):
			s.waiters.add(m.ID)
			s.closeAsk(m.ID, ClosedTimeout)
		default:
			wt := s.waiters.add(m.ID)
			s.active.Add(1)
			go s.expireAsk(m.ID, wt, s.opts.After(m.Deadline.Sub(now)))
		}
	}
	return nil
}

// recoverPending settles a message the previous daemon left pending. Its
// delivery queues lived in memory, but a bridge delivery also waits in the
// agent's durable outbox, which the agent's next launch delivers: that one
// is delivered, and failing it would have the user send it twice. A
// conversation that can be asked says whether it arrived. Any other was never
// delivered, or not knowably so, and failing it visibly beats replaying it
// twice.
func (s *Service) recoverPending(m Message) {
	if s.heldInOutbox(m) {
		s.settlePending(m, StateDelivered, "")
		return
	}
	if m.DeliveryRef != "" && s.opts.Locate != nil {
		if locator := s.opts.Locate(m.Agent); locator != nil {
			s.locateLater(m, locator)
			return
		}
	}
	s.settlePending(m, StateFailed, noteRestarted)
}

func (s *Service) heldInOutbox(m Message) bool {
	if m.DeliveryRef == "" || s.opts.Queued == nil {
		return false
	}
	held, err := s.opts.Queued(m.Agent, m.DeliveryRef)
	if err != nil {
		s.opts.Logf("chat: checking the outbox of %s for %s: %v", m.Agent, m.ID, err)
	}
	return held
}

// locateLater settles m in the background, as the lookup waits for the
// agent's session. A shutdown leaves m pending for the next daemon.
func (s *Service) locateLater(m Message, locator Locator) {
	if s.enter() != nil {
		return // closing: the next daemon asks
	}
	defer s.leave()
	// Its own queue: new messages do not wait behind the lookup.
	s.queues.enqueue("locate/"+m.Agent, func() {
		found, err := s.ask(locator, m.DeliveryRef)
		switch {
		case err == nil && found:
			s.settlePending(m, StateDelivered, "")
		case s.ctx.Err() != nil:
			s.opts.Logf("chat: looking for %s in %s cut short by shutdown", m.ID, m.Agent)
		default:
			if err != nil {
				s.opts.Logf("chat: looking for %s in %s: %v", m.ID, m.Agent, err)
			}
			s.settlePending(m, StateFailed, noteUnconfirmed)
		}
	})
}

// ask waits for the conversation, then bounds the lookup itself.
func (s *Service) ask(locator Locator, ref string) (bool, error) {
	if err := locator.Ready(s.ctx); err != nil {
		return false, fmt.Errorf("waiting for the conversation: %w", err)
	}
	ctx, cancel := context.WithTimeout(s.ctx, locateTimeout)
	defer cancel()
	return locator.Locate(ctx, ref)
}

// settlePending moves m out of pending and posts note, unless something else
// settled it first.
func (s *Service) settlePending(m Message, state, note string) {
	ok, err := s.opts.Store.Transition(m.ID, []string{StatePending}, state, nil)
	if err != nil {
		s.opts.Logf("chat: settling %s as %s: %v", m.ID, state, err)
		return
	}
	if !ok {
		return
	}
	s.publishUpdated(m.ID, ChangeState)
	if note != "" {
		s.postSystem(m.Agent, note)
	}
}

const deliveryRefPrefix = "chat-"

// deliveryRef is the id message id is delivered under: a bridge command id
// the mod dedups by, so a repeat of the same delivery is re-acked, and the
// client message id a codex prompt is found by in its thread.
func deliveryRef(id string) string { return deliveryRefPrefix + id }

// Run prunes expired attachments now and then daily until ctx ends.
func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(pruneInterval)
	defer ticker.Stop()
	for {
		if err := s.Prune(); err != nil && !errors.Is(err, ErrClosed) {
			s.opts.Logf("chat: pruning attachments: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Prune deletes attachment files past AttachmentRetention; their rows stay.
func (s *Service) Prune() error {
	if err := s.enter(); err != nil {
		return err
	}
	defer s.leave()
	paths, err := s.opts.Store.PruneAttachments(s.opts.Now().Add(-AttachmentRetention))
	if err != nil {
		return err
	}
	for _, p := range paths {
		if err := s.opts.Files.Remove(p); err != nil {
			s.opts.Logf("chat: removing %s: %v", p, err)
		}
	}
	return nil
}

// Flush waits for every queued delivery to finish.
func (s *Service) Flush() { s.queues.wait() }

// Close shuts chat down ahead of the store: it stops admitting calls, then
// cancels and waits out the asks, permission prompts and deliveries in
// flight. A delivery it cuts short stays pending, for the next daemon's
// Recover. Safe to call more than once.
func (s *Service) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.cancel()
	s.active.Wait()
	s.queues.wait()
}

func (s *Service) knownAgent(name string) bool {
	for _, a := range s.opts.Agents() {
		if a.Name == name {
			return true
		}
	}
	return false
}

// Threads lists every thread with messages.
func (s *Service) Threads() ([]Thread, error) { return s.opts.Store.Threads() }

// Messages returns a page of agent's thread.
func (s *Service) Messages(agent string, p Page) (PageResult, error) {
	if !config.IsAgentName(agent) {
		return PageResult{}, fmt.Errorf("%w: agent name %q", ErrInvalid, agent)
	}
	if p.Before != "" && !validID(p.Before) {
		return PageResult{}, fmt.Errorf("%w: before must be a message id", ErrInvalid)
	}
	msgs, more, err := s.opts.Store.Messages(agent, p)
	if err != nil {
		return PageResult{}, err
	}
	return PageResult{Messages: msgs, HasMore: more}, nil
}

// MarkRead marks agent's thread read up to id.
func (s *Service) MarkRead(agent, id string) error {
	if err := s.enter(); err != nil {
		return err
	}
	defer s.leave()
	if !config.IsAgentName(agent) || !validID(id) {
		return fmt.Errorf("%w: agent and message id required", ErrInvalid)
	}
	return s.opts.Store.MarkRead(agent, id)
}

// MaxSeenBatch caps how many agents one MarkSeen call may name.
const MaxSeenBatch = 200

// MarkSeen stamps each named agent seen now, in server time, and returns
// the stamps held (an earlier-clock write never moves one back). Every
// agent_seen event is published after the whole batch is stored. The batch
// is validated up front: one bad name rejects it all.
func (s *Service) MarkSeen(agents []string) (map[string]time.Time, error) {
	if err := s.enter(); err != nil {
		return nil, err
	}
	defer s.leave()
	if len(agents) == 0 || len(agents) > MaxSeenBatch {
		return nil, fmt.Errorf("%w: between 1 and %d agents required", ErrInvalid, MaxSeenBatch)
	}
	for _, a := range agents {
		if !config.IsAgentName(a) {
			return nil, fmt.Errorf("%w: agent name %q", ErrInvalid, a)
		}
	}
	now := s.opts.Now()
	held := make(map[string]time.Time, len(agents))
	for _, a := range agents {
		at, err := s.opts.Store.MarkSeen(a, now)
		if err != nil {
			return nil, err
		}
		held[a] = at
	}
	for _, a := range agents {
		s.publish(EventAgentSeen, &AgentSeenPayload{Agent: a, SeenAt: held[a]})
	}
	return held, nil
}

// Seen returns every agent's last-seen stamp.
func (s *Service) Seen() (map[string]time.Time, error) { return s.opts.Store.Seen() }

// OpenAsks returns every open ask and permission message, oldest first.
func (s *Service) OpenAsks() ([]Message, error) { return s.opts.Store.OpenAsks() }

// Attachment returns an attachment's record for serving.
func (s *Service) Attachment(id string) (Attachment, error) {
	if !validID(id) {
		return Attachment{}, ErrNotFound
	}
	return s.opts.Store.Attachment(id)
}

// Upload stores one file for a later message and returns its record. Audio
// uploads make that message a voice note. agent is optional: an upload
// without one is claimed by the first message that sends it.
func (s *Service) Upload(agent, filename, declaredMIME string, r io.Reader) (Attachment, error) {
	if err := s.enter(); err != nil {
		return Attachment{}, err
	}
	defer s.leave()
	if agent != "" && !config.IsAgentName(agent) {
		return Attachment{}, fmt.Errorf("%w: agent name %q", ErrInvalid, agent)
	}
	if agent != "" && !s.knownAgent(agent) {
		return Attachment{}, fmt.Errorf("%w: %s", ErrUnknownAgent, agent)
	}
	id := s.opts.IDs.New()
	br := bufio.NewReaderSize(r, 512)
	head, _ := br.Peek(512)
	mt := DetectMIME(filename, declaredMIME, head)
	path, n, err := s.opts.Files.Save(agent, id, filename, br)
	if err != nil {
		if errors.Is(err, ErrTooLarge) {
			return Attachment{}, err
		}
		return Attachment{}, fmt.Errorf("storing upload: %w", err)
	}
	a := Attachment{ID: id, Agent: agent, Filename: SanitizeFilename(filename), MIME: mt, Bytes: n, Path: path, Available: true, Created: s.opts.Now()}
	if err := s.opts.Store.InsertAttachment(a); err != nil {
		_ = s.opts.Files.Remove(path)
		return Attachment{}, err
	}
	return a, nil
}

// SendRequest is an inbound message from the apps.
type SendRequest struct {
	Text          string   `json:"text"`
	ReplyTo       string   `json:"reply_to,omitempty"`
	AttachmentIDs []string `json:"attachment_ids,omitempty"`
}

// Send records an inbound message (pending) and queues its delivery into
// the agent: voice notes are transcribed first, a stopped agent is started.
func (s *Service) Send(_ context.Context, agent string, req SendRequest) (Message, error) {
	if err := s.enter(); err != nil {
		return Message{}, err
	}
	defer s.leave()
	if !config.IsAgentName(agent) {
		return Message{}, fmt.Errorf("%w: agent name %q", ErrInvalid, agent)
	}
	if !s.knownAgent(agent) {
		return Message{}, fmt.Errorf("%w: %s", ErrUnknownAgent, agent)
	}
	if err := validateSend(req); err != nil {
		return Message{}, err
	}
	if req.ReplyTo != "" {
		target, err := s.opts.Store.Message(req.ReplyTo)
		if err != nil || target.Agent != agent {
			return Message{}, fmt.Errorf("%w: reply_to %s is not a message in %s's thread", ErrInvalid, req.ReplyTo, agent)
		}
	}
	kind, err := s.inboundKind(agent, req.AttachmentIDs)
	if err != nil {
		return Message{}, err
	}
	m, err := s.insert(Message{Agent: agent, Direction: DirectionIn, Kind: kind, Text: strings.TrimSpace(req.Text), ReplyTo: req.ReplyTo, State: StatePending}, nil, req.AttachmentIDs, nil)
	if errors.Is(err, ErrUnusable) {
		return Message{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if err != nil {
		return Message{}, err
	}
	stored, err := s.opts.Store.Message(m.ID)
	if err != nil {
		return Message{}, err
	}
	s.publish(EventMessage, messageEvent(stored))
	s.queues.enqueue(agent, func() { s.deliver(stored) })
	return stored, nil
}

func validateSend(req SendRequest) error {
	switch {
	case strings.TrimSpace(req.Text) == "" && len(req.AttachmentIDs) == 0:
		return fmt.Errorf("%w: a message needs text or attachments", ErrInvalid)
	case len(req.Text) > MaxTextBytes:
		return fmt.Errorf("%w: text exceeds %d bytes", ErrInvalid, MaxTextBytes)
	case len(req.AttachmentIDs) > MaxAttachmentsPerMessage:
		return fmt.Errorf("%w: at most %d attachments", ErrInvalid, MaxAttachmentsPerMessage)
	}
	for _, id := range req.AttachmentIDs {
		if !validID(id) {
			return fmt.Errorf("%w: attachment id %q", ErrInvalid, id)
		}
	}
	return nil
}

// inboundKind is voice when any upload is audio, file for other uploads,
// else text. Uploads must be agent's own and unused.
func (s *Service) inboundKind(agent string, ids []string) (string, error) {
	kind := KindText
	for _, id := range ids {
		a, err := s.opts.Store.Attachment(id)
		if err != nil || (a.Agent != agent && a.Agent != "") || a.MessageID != "" {
			return "", fmt.Errorf("%w: attachment %s is not an unused upload for %s", ErrInvalid, id, agent)
		}
		switch {
		case IsAudio(a.MIME):
			kind = KindVoice
		case kind == KindText:
			kind = KindFile
		}
	}
	return kind, nil
}

// deliver runs on agent's serial queue: transcribe, frame, deliver, then
// record the capture and the outcome.
func (s *Service) deliver(m Message) {
	ctx, cancel := context.WithTimeout(s.ctx, deliverTimeout)
	defer cancel()
	d := Delivery{Text: m.Text, Voice: m.Kind == KindVoice, Duplicate: m.Duplicate}
	for _, a := range m.Attachments {
		if a.Path != "" {
			d.Attachments = append(d.Attachments, a.Path)
		}
	}
	if d.Voice {
		d.Transcript, d.TranscriptionFailed = s.transcribe(ctx, m)
	}
	if m.ReplyTo != "" {
		if target, err := s.opts.Store.Message(m.ReplyTo); err == nil {
			d.ReplyTo = &target
		}
	}
	prompt := FramePrompt(d)
	// The capture is recorded before delivery so even an instant turn's
	// Stop hook finds it.
	// A duplicate answer turn has none: the agent's "already handled"
	// reply is not worth posting to the thread.
	if !m.Duplicate {
		capture := Capture{MessageID: m.ID, Agent: m.Agent, Prompt: prompt, DeliveredAt: s.opts.Now()}
		if err := s.opts.Store.AddCapture(capture); err != nil {
			s.opts.Logf("chat: recording capture for %s: %v", m.ID, err)
		}
	}
	// The ref is stored before delivery: a restart while the delivery waits
	// in the agent's outbox must find it there (see recoverPending).
	ref := deliveryRef(m.ID)
	if err := s.opts.Store.SetDeliveryRef(m.ID, ref); err != nil {
		s.opts.Logf("chat: recording the delivery ref of %s: %v", m.ID, err)
	}
	captured, err := s.opts.Deliver.Deliver(ctx, m.Agent, prompt, ref, func() {
		s.postSystem(m.Agent, "Starting "+m.Agent+"…")
	})
	s.finishDelivery(m, captured, err)
}

// finishDelivery records what a delivery came to: the message's state, and
// whether its capture stays.
func (s *Service) finishDelivery(m Message, captured bool, err error) {
	unknown := errors.Is(err, ErrDeliveryUnknown)
	cutShort := err != nil && s.ctx.Err() != nil
	if !captured || (err != nil && !unknown && !cutShort) {
		if _, rmErr := s.opts.Store.RemoveCapture(m.ID); rmErr != nil {
			s.opts.Logf("chat: clearing capture %s: %v", m.ID, rmErr)
		}
	}
	switch {
	case cutShort:
		// Cut short by shutdown: left pending for the next daemon's Recover,
		// which knows whether the agent has it.
		s.opts.Logf("chat: delivery of %s to %s cut short by shutdown: %v", m.ID, m.Agent, err)
	case unknown:
		s.opts.Logf("chat: delivering %s to %s: %v", m.ID, m.Agent, err)
		s.settlePending(m, StateFailed, noteUnconfirmed)
	case err != nil:
		s.opts.Logf("chat: delivering %s to %s: %v", m.ID, m.Agent, err)
		s.settlePending(m, StateFailed, "")
		s.postSystem(m.Agent, "Delivery failed: "+clipRunes(err.Error(), 300))
	default:
		s.settlePending(m, StateDelivered, "")
	}
}

// transcribe transcribes m's first audio attachment, storing and announcing
// the transcript; failed reports that it could not.
func (s *Service) transcribe(ctx context.Context, m Message) (transcript string, failed bool) {
	for _, a := range m.Attachments {
		if !IsAudio(a.MIME) || a.Path == "" {
			continue
		}
		if s.opts.Transcribe == nil {
			return "", true
		}
		text, err := s.opts.Transcribe(ctx, a.Path)
		if err != nil {
			s.opts.Logf("chat: transcribing %s: %v", m.ID, err)
			return "", true
		}
		if err := s.opts.Store.SetTranscript(m.ID, text); err != nil {
			s.opts.Logf("chat: storing transcript of %s: %v", m.ID, err)
		}
		s.publishUpdated(m.ID, ChangeTranscript)
		return text, false
	}
	return "", true
}

// insert stores m — with its new attachments add and the earlier uploads
// link — under insertMu, taking its id and time there; taken (may be nil)
// sees the id first.
func (s *Service) insert(m Message, add []Attachment, link []string, taken func(id string)) (Message, error) {
	return s.insertWith(m, func(m Message) error {
		if taken != nil {
			taken(m.ID)
		}
		return s.opts.Store.InsertMessageWith(m, add, link)
	})
}

// insertWith gives m its id and time under insertMu and stores it with
// write, which must store m itself (the ordering guarantee on insertMu).
func (s *Service) insertWith(m Message, write func(Message) error) (Message, error) {
	s.insertMu.Lock()
	defer s.insertMu.Unlock()
	m.ID, m.TS = s.opts.IDs.New(), s.opts.Now()
	if err := write(m); err != nil {
		return Message{}, err
	}
	return m, nil
}

// Note adds a daemon note to agent's thread, for something about the agent the
// user should see. After Close it does nothing.
func (s *Service) Note(agent, text string) {
	if s.enter() != nil {
		return
	}
	defer s.leave()
	s.postSystem(agent, text)
}

// postSystem adds a daemon note to agent's thread.
func (s *Service) postSystem(agent, text string) {
	m, err := s.insert(Message{Agent: agent, Direction: DirectionOut, Kind: KindSystem, Text: text}, nil, nil, nil)
	if err != nil {
		s.opts.Logf("chat: system note for %s: %v", agent, err)
		return
	}
	s.publish(EventMessage, messageEvent(m))
}

func (s *Service) publish(t observe.EventType, p observe.Payload) {
	if s.opts.Publish != nil {
		s.opts.Publish.Publish(observe.Event{Type: t, Payload: p})
	}
}

func (s *Service) publishUpdated(id, change string) {
	m, err := s.opts.Store.Message(id)
	if err != nil {
		s.opts.Logf("chat: reading %s for an update event: %v", id, err)
		return
	}
	s.publish(EventUpdated, updatedEvent(m, change))
}

// serialQueues runs each agent's jobs one at a time, in order.
type serialQueues struct {
	mu      sync.Mutex
	pending map[string][]func()
	wg      sync.WaitGroup
}

func newSerialQueues() *serialQueues { return &serialQueues{pending: map[string][]func(){}} }

func (q *serialQueues) enqueue(key string, job func()) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.wg.Add(1)
	_, running := q.pending[key]
	q.pending[key] = append(q.pending[key], job)
	if !running {
		go q.drain(key)
	}
}

func (q *serialQueues) drain(key string) {
	for {
		q.mu.Lock()
		jobs := q.pending[key]
		if len(jobs) == 0 {
			delete(q.pending, key)
			q.mu.Unlock()
			return
		}
		job := jobs[0]
		q.pending[key] = jobs[1:]
		q.mu.Unlock()
		job()
		q.wg.Done()
	}
}

func (q *serialQueues) wait() { q.wg.Wait() }
