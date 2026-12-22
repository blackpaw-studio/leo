package chat

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/blackpaw-studio/leo/internal/config"
)

// Ask limits.
const (
	MaxAskOptions = 12
	// DefaultAskTimeout is the deadline of an ask with no timeout and no
	// agent to hand a late answer to (a task run's ask). An agent's own ask
	// has no deadline by default.
	DefaultAskTimeout = 300 * time.Second
	MaxAskTimeout     = time.Hour
	// MaxPostFiles caps the files one leo_chat_post copies.
	MaxPostFiles = MaxAttachmentsPerMessage
)

// taskCallerPrefix starts the process name of a headless task run.
const taskCallerPrefix = "task:"

// PostRequest is leo_chat_post. Caller is the calling process (an agent
// name, or task:<name> for a headless run); Task and RunID come from the
// run's LEO_TASK / LEO_RUN_ID.
type PostRequest struct {
	Caller string
	Task   string
	RunID  string
	Text   string
	Files  []string
}

// withRun fills in the task run a caller's chat output belongs to when the
// caller names none: an agent running a persistent task's turn has no
// LEO_TASK of its own (it serves every turn), so the run is the one the
// daemon has in flight in it.
func (s *Service) withRun(caller, task, runID string) (string, string) {
	if task != "" || s.opts.TaskRun == nil || strings.HasPrefix(caller, taskCallerPrefix) {
		return task, runID
	}
	if t, r, ok := s.opts.TaskRun(caller); ok {
		return t, r
	}
	return task, runID
}

// thread resolves the thread a caller posts to: its own for an agent, the
// task owner's for a run. note is a system note to post first (the owner
// was missing).
func (s *Service) thread(caller, task string) (agent, note string, err error) {
	if task != "" {
		cfg, err := s.opts.Config()
		if err != nil {
			return "", "", fmt.Errorf("loading config: %w", err)
		}
		if _, ok := cfg.Tasks[task]; !ok {
			return "", "", fmt.Errorf("%w: unknown task %q", ErrInvalid, task)
		}
		owner := ResolveOwner(cfg, task, s.opts.Agents())
		if owner.Missing != "" {
			note = fmt.Sprintf("Task %s names owner %q, which is not an agent; its output posts here.", task, owner.Missing)
		}
		return owner.Agent, note, nil
	}
	if strings.HasPrefix(caller, taskCallerPrefix) {
		return "", "", fmt.Errorf("%w: a task run must report LEO_TASK", ErrInvalid)
	}
	if !config.IsAgentName(caller) {
		return "", "", fmt.Errorf("%w: %q is not an agent; only supervised agents and task runs may use Leo Chat", ErrInvalid, caller)
	}
	if !s.knownAgent(caller) {
		return "", "", fmt.Errorf("%w: %q is not a supervised agent", ErrInvalid, caller)
	}
	return caller, "", nil
}

// Post adds an agent's (or a task run's) message to its thread, copying
// files into the attachment store.
func (s *Service) Post(_ context.Context, req PostRequest) (Message, error) {
	if err := s.enter(); err != nil {
		return Message{}, err
	}
	defer s.leave()
	text := strings.TrimSpace(req.Text)
	switch {
	case text == "" && len(req.Files) == 0:
		return Message{}, fmt.Errorf("%w: post needs text or files", ErrInvalid)
	case len(req.Text) > MaxTextBytes:
		return Message{}, fmt.Errorf("%w: text exceeds %d bytes", ErrInvalid, MaxTextBytes)
	case len(req.Files) > MaxPostFiles:
		return Message{}, fmt.Errorf("%w: at most %d files", ErrInvalid, MaxPostFiles)
	}
	req.Task, req.RunID = s.withRun(req.Caller, req.Task, req.RunID)
	agent, note, err := s.thread(req.Caller, req.Task)
	if err != nil {
		return Message{}, err
	}
	if note != "" {
		s.postSystem(agent, note)
	}
	kind := KindText
	switch {
	case req.Task != "":
		kind = KindTask
	case text == "":
		kind = KindFile
	}
	m := Message{Agent: agent, Direction: DirectionOut, Kind: kind, Text: text}
	if req.Task != "" {
		m.Task, m.RunID = req.Task, req.RunID
	}
	// The files are copied before the message takes its id (see insert):
	// a slow copy must not hold an id that later messages pass.
	files, err := s.copyFiles(agent, req.Files)
	if err != nil {
		return Message{}, err
	}
	return s.storeOutbound(m, files)
}

// SenderClientPrefix starts the Sender of a message an API client posted;
// the client's name follows.
const SenderClientPrefix = "client:"

// ClientPostRequest is a message an API client drops into an agent's thread.
type ClientPostRequest struct {
	Agent  string
	Client string
	Text   string
}

// PostFromClient adds an API client's text to agent's thread as an outbound
// message, like Post. It delivers nothing, so no turn starts and no agent
// wakes, and it never joins an agent's in-flight task.
func (s *Service) PostFromClient(_ context.Context, req ClientPostRequest) (Message, error) {
	if err := s.enter(); err != nil {
		return Message{}, err
	}
	defer s.leave()
	text := strings.TrimSpace(req.Text)
	switch {
	case text == "":
		return Message{}, fmt.Errorf("%w: post needs text", ErrInvalid)
	case len(req.Text) > MaxTextBytes:
		return Message{}, fmt.Errorf("%w: text exceeds %d bytes", ErrInvalid, MaxTextBytes)
	case !s.knownAgent(req.Agent):
		return Message{}, fmt.Errorf("%w: %s", ErrUnknownAgent, req.Agent)
	}
	return s.storeOutbound(Message{Agent: req.Agent, Direction: DirectionOut, Kind: KindText, Text: text, Sender: SenderClientPrefix + req.Client}, nil)
}

// storeOutbound inserts m with its attachments, then publishes the stored
// message. On an insert failure the attachment copies are removed.
func (s *Service) storeOutbound(m Message, files []Attachment) (Message, error) {
	m, err := s.insert(m, files, nil, nil)
	if err != nil {
		s.removeFiles(files)
		return Message{}, err
	}
	stored, err := s.opts.Store.Message(m.ID)
	if err != nil {
		return Message{}, err
	}
	s.publish(EventMessage, messageEvent(stored))
	return stored, nil
}

// copyFiles copies each file into the store, returning the attachments for
// the message that carries them. On any failure the copies already made are
// removed.
func (s *Service) copyFiles(agent string, files []string) ([]Attachment, error) {
	var stored []Attachment
	for _, src := range files {
		id := s.opts.IDs.New()
		path, name, n, err := s.opts.Files.Copy(agent, id, src)
		if err != nil {
			s.removeFiles(stored)
			return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		stored = append(stored, Attachment{ID: id, Agent: agent, Filename: name, MIME: DetectMIME(name, "", nil), Bytes: n, Path: path, Created: s.opts.Now()})
	}
	return stored, nil
}

func (s *Service) removeFiles(as []Attachment) {
	for _, a := range as {
		_ = s.opts.Files.Remove(a.Path)
	}
}

// AskRequest is leo_chat_ask: a new question, or with MessageID the resume
// of one an earlier call left pending.
type AskRequest struct {
	Caller   string
	Task     string
	RunID    string
	Question string
	// Options (legacy: buttons) and Input are alternatives; give one.
	Options []Option
	Input   *Input
	// Timeout is the ask's deadline; 0 means none (except for an ask with no
	// agent to deliver a late answer to, which gets DefaultAskTimeout).
	Timeout   time.Duration
	MessageID string
	// Wait bounds this call's wait (0: until the ask settles). A call can be
	// cut off sooner than the ask's own deadline — a harness kills a tool
	// call at its MCP ceiling — so the ask outlives the call and is resumed.
	Wait time.Duration
	// NoWait returns Pending at once instead of waiting (Wait is ignored).
	// The ask's deadline is unaffected.
	NoWait bool
}

// AskResult is leo_chat_ask's answer: the chosen values with their labels,
// and any free text. Pending says the call's wait ended with the question
// still open: ask again with MessageID to keep waiting. TimedOut says the
// ask closed without an answer, and ClosedReason why.
type AskResult struct {
	Values       []string `json:"values"`
	Labels       []string `json:"labels"`
	Text         string   `json:"text"`
	TimedOut     bool     `json:"timed_out"`
	ClosedReason string   `json:"closed_reason,omitempty"`
	Pending      bool     `json:"pending,omitempty"`
	MessageID    string   `json:"message_id,omitempty"`
}

// noAnswer is the result of an ask that has no answer (yet): empty, not
// null, lists.
func noAnswer(id string) AskResult {
	return AskResult{Values: []string{}, Labels: []string{}, MessageID: id}
}

// validateAsk checks req and resolves its input.
func validateAsk(req AskRequest) (Input, time.Duration, error) {
	timeout := req.Timeout
	switch {
	case strings.TrimSpace(req.Question) == "":
		return Input{}, 0, fmt.Errorf("%w: question is required", ErrInvalid)
	case len(req.Question) > MaxTextBytes:
		return Input{}, 0, fmt.Errorf("%w: question exceeds %d bytes", ErrInvalid, MaxTextBytes)
	case timeout < 0 || timeout > MaxAskTimeout:
		return Input{}, 0, fmt.Errorf("%w: timeout must be at most %s", ErrInvalid, MaxAskTimeout)
	case req.Wait < 0:
		return Input{}, 0, fmt.Errorf("%w: wait must not be negative", ErrInvalid)
	}
	input, err := resolveInput(req.Options, req.Input)
	if err != nil {
		return Input{}, 0, err
	}
	return input, timeout, nil
}

// Ask posts a question with an answer input to the caller's thread and waits for
// the answer: until it is answered, withdrawn, or its own deadline (Timeout,
// if it has one) passes, which expires it, or until the call's Wait or ctx
// ends first, which leaves it open and the result Pending.
func (s *Service) Ask(ctx context.Context, req AskRequest) (AskResult, error) {
	if err := s.enter(); err != nil {
		return AskResult{}, err
	}
	defer s.leave()
	if req.MessageID != "" {
		return s.resumeAsk(ctx, req)
	}
	input, timeout, err := validateAsk(req)
	if err != nil {
		return AskResult{}, err
	}
	req.Task, req.RunID = s.withRun(req.Caller, req.Task, req.RunID)
	agent, note, err := s.thread(req.Caller, req.Task)
	if err != nil {
		return AskResult{}, err
	}
	if note != "" {
		s.postSystem(agent, note)
	}
	if timeout == 0 && req.Caller != agent {
		// A task run (or a persistent task's foreign owner) has no agent to
		// hand a late answer to: don't leave its ask open forever.
		timeout = DefaultAskTimeout
	}
	m := Message{Agent: agent, Direction: DirectionOut, Kind: KindAsk, Text: strings.TrimSpace(req.Question), State: StateOpen, Input: &input, Asker: req.Caller}
	if req.Task != "" {
		m.Task, m.RunID = req.Task, req.RunID
	}
	if timeout > 0 {
		m.Deadline = s.opts.Now().Add(timeout)
	}
	m, wt, err := s.insertOpen(m)
	if err != nil {
		return AskResult{}, err
	}
	if timeout > 0 {
		deadline := s.opts.After(timeout)
		// The deadline is the ask's own: the call holds no lease on it. Close
		// waits for it (active), and cancelling s.ctx ends it.
		s.active.Add(1)
		go s.expireAsk(m.ID, wt, deadline)
	}
	return s.waitAsk(ctx, m.ID, wt, req.Wait, req.NoWait), nil
}

// expireAsk times ask id out at its deadline unless it settles first.
// Shutdown ends it without expiring the ask: the next daemon re-arms it.
func (s *Service) expireAsk(id string, wt *waiter, deadline <-chan time.Time) {
	defer s.active.Done()
	select {
	case <-wt.done:
	case <-deadline:
		s.closeAsk(id, ClosedTimeout)
	case <-s.ctx.Done():
	}
}

// closeAsk expires open ask id with reason, settling its waiter and
// announcing it. It reports whether this call closed it: only the winner of
// the store's compare-and-swap settles.
func (s *Service) closeAsk(id, reason string) bool {
	ok, err := s.opts.Store.CloseAsk(id, reason)
	if err != nil {
		s.opts.Logf("chat: closing ask %s: %v", id, err)
		return false
	}
	if !ok {
		return false
	}
	s.waiters.settle(id, nil)
	s.publishUpdated(id, ChangeState)
	return true
}

// waitAsk waits for ask id to settle, up to window (0: no bound), ctx's end
// or shutdown, any of which leaves it pending. The call counts as blocked
// on the ask while it waits, so an answer it receives is also delivered to
// the agent as a user turn marked as a duplicate (see Answer).
func (s *Service) waitAsk(ctx context.Context, id string, wt *waiter, window time.Duration, noWait bool) AskResult {
	if !s.waiters.join(wt) {
		return s.askOutcome(id) // settled before this call could count itself
	}
	var windowEnd <-chan time.Time
	var poll <-chan struct{}
	switch {
	case noWait:
		closed := make(chan struct{})
		close(closed)
		poll = closed
	case window > 0:
		windowEnd = s.opts.After(window)
	}
	select {
	case <-wt.done:
	case <-poll:
	case <-windowEnd:
	case <-ctx.Done():
	case <-s.ctx.Done():
	}
	if s.waiters.leave(wt) {
		if ctx.Err() == nil {
			return s.askOutcome(id)
		}
		// The answer landed while this call counted as its reader, but the
		// caller is gone. Answer delivers every answer as a user turn, so
		// the agent still gets it (marked as a duplicate of a result this
		// call can no longer return, which the note's wording covers).
	}
	res := noAnswer(id)
	res.Pending = true
	return res
}

// askOutcome is an ask's result from the store: the answer, pending while it
// is open, else closed without one.
func (s *Service) askOutcome(id string) AskResult {
	res := noAnswer(id)
	m, err := s.opts.Store.Message(id)
	switch {
	case err != nil:
		res.TimedOut = true
	case m.State == StateOpen:
		res.Pending = true
	case m.State == StateAnswered && m.Answer != nil:
		res.Values = append(res.Values, m.Answer.Values...)
		res.Labels = labelsOf(m.Input, m.Answer.Values)
		res.Text = m.Answer.Text
	default:
		res.TimedOut = true
		res.ClosedReason = m.ClosedReason
	}
	return res
}

// resumeAsk waits again on an ask an earlier call of the same caller left
// pending.
func (s *Service) resumeAsk(ctx context.Context, req AskRequest) (AskResult, error) {
	switch {
	case !validID(req.MessageID):
		return AskResult{}, fmt.Errorf("%w: message_id must be a message id", ErrInvalid)
	case req.Question != "" || len(req.Options) > 0 || req.Input != nil:
		return AskResult{}, fmt.Errorf("%w: resume an ask with message_id alone", ErrInvalid)
	case req.Wait < 0:
		return AskResult{}, fmt.Errorf("%w: wait must not be negative", ErrInvalid)
	}
	task, _ := s.withRun(req.Caller, req.Task, req.RunID)
	agent, _, err := s.thread(req.Caller, task)
	if err != nil {
		return AskResult{}, err
	}
	m, err := s.opts.Store.Message(req.MessageID)
	if err != nil || m.Agent != agent || m.Kind != KindAsk || (m.Input != nil && m.Input.Type == InputQuestions) {
		return AskResult{}, fmt.Errorf("%w: %s is not an ask in %s's thread", ErrInvalid, req.MessageID, agent)
	}
	wt, ok := s.waiters.get(m.ID)
	if !ok {
		return s.askOutcome(m.ID), nil
	}
	return s.waitAsk(ctx, m.ID, wt, req.Wait, req.NoWait), nil
}

// AnswerOrigin is the route an answer arrived on, which decides what it may
// settle.
type AnswerOrigin int

const (
	// OriginSocket is the daemon's unix socket, authenticated only by the
	// file's mode: any process of the same user reaches it, an agent's
	// included.
	OriginSocket AnswerOrigin = iota
	// OriginOperator is an operator-authenticated request (the operator
	// token, or a trusted proxy's SSO identity): the person themselves.
	OriginOperator
)

// Answer settles an open ask or permission message from the apps. Its
// text is trimmed before it is checked against the message's input.
//
// A denied-action card's Approve lets an action the classifier denied run, so
// only an OriginOperator answer may settle one: anything else is ErrForbidden
// and leaves the card open. Answering any other message needs no particular
// origin.
func (s *Service) Answer(agent, id string, answer Answer, origin AnswerOrigin) (Message, error) {
	if err := s.enter(); err != nil {
		return Message{}, err
	}
	defer s.leave()
	m, err := s.opts.Store.Message(id)
	if err != nil || m.Agent != agent {
		return Message{}, ErrNotFound
	}
	if isDeniedCard(m) && origin != OriginOperator {
		return Message{}, ErrForbidden
	}
	answer = trimmedAnswer(answer)
	if err := validAnswer(m, answer); err != nil {
		return Message{}, err
	}
	if m.State != StateOpen {
		return Message{}, ErrConflict
	}
	ok, err := s.opts.Store.Transition(id, []string{StateOpen}, StateAnswered, &answer)
	if err != nil {
		return Message{}, err
	}
	if !ok {
		return Message{}, ErrConflict
	}
	blocked := s.waiters.settle(id, &answer)
	s.publishUpdated(id, ChangeAnswer)
	stored, err := s.opts.Store.Message(id)
	if err != nil {
		return Message{}, err
	}
	if isDeniedCard(stored) {
		s.settleDeniedCard(stored, len(answer.Values) == 1 && answer.Values[0] == "allow")
		return stored, nil
	}
	// A blocked call returned the answer as a tool result, and a call that
	// gave up waiting still wants it: the answer is delivered as a turn too,
	// marked so the agent does not act twice. Neither unlocks an action auto
	// mode denied (see denied.go).
	s.deliverAnswer(stored, blocked > 0)
	return stored, nil
}

// trimmedAnswer returns a with its free text, and that of each question's
// answer, trimmed. It leaves a itself untouched.
func trimmedAnswer(a Answer) Answer {
	a.Text = strings.TrimSpace(a.Text)
	if a.Answers == nil {
		return a
	}
	answers := make(map[string]QuestionAnswer, len(a.Answers))
	for id, qa := range a.Answers {
		qa.Text = strings.TrimSpace(qa.Text)
		answers[id] = qa
	}
	a.Answers = answers
	return a
}

// deliverAnswer delivers an answer to the agent that asked, as an inbound
// chat message replying to the ask: through the usual delivery, so a
// suspended agent resumes for it. duplicate says a blocked call already
// returned the same answer, and flags the message so the agent is told and
// its reply is not captured. An ask with no agent to hand it to (a task
// run's) is skipped; a resume still returns the answer. A questions card is
// never delivered: its hook waits on no one's reply.
func (s *Service) deliverAnswer(ask Message, duplicate bool) {
	if ask.Kind != KindAsk || ask.State != StateAnswered || ask.Answer == nil || ask.Asker != ask.Agent {
		return
	}
	if ask.Input != nil && ask.Input.Type == InputQuestions {
		return // its tool call is gone: nothing can receive the answers
	}
	reply, err := s.insert(Message{Agent: ask.Agent, Direction: DirectionIn, Kind: KindText, Text: answerText(ask), ReplyTo: ask.ID, State: StatePending, Duplicate: duplicate}, nil, nil, nil)
	if err != nil {
		s.opts.Logf("chat: storing the late answer to %s: %v", ask.ID, err)
		return
	}
	stored, err := s.opts.Store.Message(reply.ID)
	if err != nil {
		s.opts.Logf("chat: reading the late answer to %s: %v", ask.ID, err)
		return
	}
	s.publish(EventMessage, messageEvent(stored))
	stored.Duplicate = duplicate // in-memory only: the store does not keep it
	s.queues.enqueue(ask.Agent, func() { s.deliver(stored) })
}

// validAnswer checks answer against the input of an ask or permission
// message.
func validAnswer(m Message, answer Answer) error {
	if (m.Kind != KindAsk && m.Kind != KindPermission) || m.Input == nil {
		return fmt.Errorf("%w: only ask and permission messages take answers", ErrInvalid)
	}
	return validAnswerFor(*m.Input, answer)
}

// Dismiss closes an open questions card from the apps, as dismissed: the
// user would rather answer in the terminal, so the hook waiting on it
// returns no decision and Claude's own dialog stands. A message that is not
// a questions card is invalid; one already settled conflicts.
func (s *Service) Dismiss(agent, id string) (Message, error) {
	if err := s.enter(); err != nil {
		return Message{}, err
	}
	defer s.leave()
	m, err := s.opts.Store.Message(id)
	if err != nil || m.Agent != agent {
		return Message{}, ErrNotFound
	}
	if m.Kind != KindAsk || m.Input == nil || m.Input.Type != InputQuestions {
		return Message{}, fmt.Errorf("%w: only a questions card can be dismissed", ErrInvalid)
	}
	if m.State != StateOpen || !s.closeAsk(id, ClosedDismissed) {
		return Message{}, ErrConflict
	}
	return s.opts.Store.Message(id)
}

// WithdrawRequest is leo_chat_ask_withdraw. Caller is the calling process, as
// in AskRequest.
type WithdrawRequest struct {
	Caller    string
	MessageID string
}

// WithdrawAsk closes the caller's own open ask: it expires as withdrawn and
// whatever waits on it wakes. Ownership is the asker recorded with the ask,
// not the caller's current task context. Another caller's ask is refused, and
// one that is no longer open conflicts.
func (s *Service) WithdrawAsk(_ context.Context, req WithdrawRequest) (Message, error) {
	if err := s.enter(); err != nil {
		return Message{}, err
	}
	defer s.leave()
	if !validID(req.MessageID) {
		return Message{}, fmt.Errorf("%w: message_id must be a message id", ErrInvalid)
	}
	m, err := s.opts.Store.Message(req.MessageID)
	if err != nil || m.Kind != KindAsk || m.Asker == "" || m.Asker != req.Caller {
		return Message{}, fmt.Errorf("%w: %s is not your ask", ErrInvalid, req.MessageID)
	}
	if m.State != StateOpen || !s.closeAsk(m.ID, ClosedWithdrawn) {
		return Message{}, ErrConflict
	}
	return s.opts.Store.Message(m.ID)
}

// CloseAsksOf closes agent's open asks as agent_gone, for an agent that was
// stopped or removed: nothing is left to answer them to. Idle suspension and
// restarts do not call it.
func (s *Service) CloseAsksOf(agent string) {
	if s.enter() != nil {
		return
	}
	defer s.leave()
	ids, err := s.opts.Store.CloseAsksOf(agent, ClosedAgentGone)
	if err != nil {
		s.opts.Logf("chat: closing the asks of %s: %v", agent, err)
	}
	for _, id := range ids {
		s.waiters.settle(id, nil)
		s.publishUpdated(id, ChangeState)
	}
}

// HistoryRequest is leo_chat_history.
type HistoryRequest struct {
	Caller  string
	RunTask string // the calling run's LEO_TASK, which picks the owner's thread
	Page    Page
}

// History returns a page of the caller's own thread.
func (s *Service) History(_ context.Context, req HistoryRequest) (PageResult, error) {
	task, _ := s.withRun(req.Caller, req.RunTask, "")
	agent, _, err := s.thread(req.Caller, task)
	if err != nil {
		return PageResult{}, err
	}
	return s.Messages(agent, req.Page)
}
