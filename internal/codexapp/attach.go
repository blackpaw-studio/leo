package codexapp

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"time"
)

const (
	reconnectMin = 100 * time.Millisecond
	reconnectMax = 5 * time.Second
	// statusPoll is how often the status file is read while the wrapper has
	// not said how it started, or not yet recorded a thread.
	statusPoll = 150 * time.Millisecond
	// confirmPoll and confirmPolls bound how long the status file is given to
	// agree that a thread is on screen (2 s): the wrapper sees the same
	// notification and writes the file just after.
	confirmPoll  = 50 * time.Millisecond
	confirmPolls = 40
)

// link is one connection's worth of a Session.
type link struct {
	conn    *Conn
	tracker *Tracker
	ctx     context.Context
	cancel  context.CancelFunc
	changed chan struct{} // the current thread changed
}

func (l *link) signalChange() {
	select {
	case l.changed <- struct{}{}:
	default:
	}
}

// Run attaches and stays attached until ctx ends, Close is called, or the
// launch turns out to have no app-server. Call it once.
func (s *Session) Run(ctx context.Context) {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.wg.Add(1)
	s.mu.Unlock()
	defer s.wg.Done()
	defer context.AfterFunc(ctx, s.cancel)()

	backoff := reconnectMin
	for s.ctx.Err() == nil {
		switch s.probe() {
		case probeDirect:
			s.settleDirect()
			return
		case probeWaiting:
			s.sleep(statusPoll)
			continue
		}
		lk, err := s.attach()
		if err != nil {
			s.deps.Logf("codexapp: attach: %v", err)
			s.sleep(backoff)
			backoff = min(2*backoff, reconnectMax)
			continue
		}
		s.serve(lk)
		s.detach(lk)
		backoff = reconnectMin
		s.sleep(backoff)
	}
}

type probeResult int

const (
	probeWaiting probeResult = iota // the wrapper has not decided yet
	probeReady                      // an app-server should be listening
	probeDirect                     // there is no app-server
)

func (s *Session) probe() probeResult {
	status, err := s.launch.ReadStatus()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.deps.Logf("codexapp: %v", err)
		return probeWaiting
	}
	if status.Mode == ModeDirect {
		s.deps.Logf("codexapp: launch %s runs codex directly: %s", s.launch.ID, status.Reason)
		return probeDirect
	}
	// Without a status, only an adopted launch says anything by its lock: a
	// new one may simply not have taken it yet, and probing would get in the
	// way.
	if status.Mode != ModeAppServer && !s.deps.Adopted {
		return probeWaiting
	}
	held, err := s.launch.lockHeld()
	switch {
	case err != nil:
		s.deps.Logf("%v", err)
		return probeWaiting
	case !held:
		return probeDirect
	case status.Mode == ModeAppServer:
		return probeReady
	}
	return probeWaiting
}

func (s *Session) settleDirect() {
	s.mu.Lock()
	s.mode = ModeDirect
	s.mu.Unlock()
	s.settle()
}

func (s *Session) sleep(d time.Duration) {
	select {
	case <-s.ctx.Done():
	case <-s.deps.After(d):
	}
}

// attach connects, then seeds from the status file. The connection holds what
// the server sends meanwhile, and replays it once the handler is set.
func (s *Session) attach() (*link, error) {
	conn, err := Dial(s.ctx, s.launch.Socket())
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(s.ctx)
	lk := &link{conn: conn, ctx: ctx, cancel: cancel, changed: make(chan struct{}, 1)}
	lk.tracker = NewTracker(conn, s.seed(), func(Current) { s.publish(lk) })
	lk.tracker.confirm = func(id string) bool { return s.fileAgrees(ctx, id) }
	s.mu.Lock()
	s.link, s.mode = lk, ModeAppServer
	s.mu.Unlock()
	s.publish(lk) // a change made while disconnected
	conn.OnNotify(func(method string, raw json.RawMessage) { s.handle(lk, method, raw) })
	return lk, nil
}

// seed is the status file's thread, or else the last one known.
func (s *Session) seed() Current {
	s.mu.Lock()
	last := s.last
	s.mu.Unlock()
	status, err := s.launch.ReadStatus()
	if err != nil {
		s.deps.Logf("codexapp: %v", err)
		return last
	}
	if status.Thread == "" {
		return last
	}
	used := status.Used || (status.Thread == last.Thread && last.Used)
	return Current{Thread: status.Thread, Used: used}
}

func (s *Session) handle(lk *link, method string, raw json.RawMessage) {
	if err := lk.tracker.Handle(lk.ctx, method, raw); err != nil {
		s.deps.Logf("%v", err)
	}
}

// fileAgrees reports whether the status file comes to name id as the current
// thread. The wrapper has followed since before the TUI started, so it is the
// authority on which thread is newer. A file that names none does not object.
func (s *Session) fileAgrees(ctx context.Context, id string) bool {
	for attempt := 0; ; attempt++ {
		status, err := s.launch.ReadStatus()
		if err != nil {
			s.deps.Logf("codexapp: %v", err)
			return true
		}
		if status.Thread == "" || status.Thread == id {
			return true
		}
		if attempt == confirmPolls {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-s.deps.After(confirmPoll):
		}
	}
}

// serve returns when the connection ends or the Session does.
func (s *Session) serve(lk *link) {
	for {
		var poll <-chan time.Time
		if lk.tracker.Current().Thread == "" {
			poll = s.deps.After(statusPoll)
		}
		select {
		case <-s.ctx.Done():
			return
		case <-lk.conn.Done():
			s.deps.Logf("codexapp: disconnected: %v", lk.conn.Err())
			return
		case <-lk.changed:
		case <-poll:
			lk.tracker.seed(s.seed())
		}
	}
}

func (s *Session) detach(lk *link) {
	s.mu.Lock()
	s.link = nil
	s.mu.Unlock()
	lk.cancel()
	_ = lk.conn.Close()
}
