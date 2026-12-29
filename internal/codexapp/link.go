package codexapp

import (
	"context"
	"slices"
	"sync"
)

// link is one connection's worth of a Session: what has to be redone after a
// reconnect, and the goroutines that end with the connection.
type link struct {
	conn    *Conn
	tracker *Tracker
	ctx     context.Context
	cancel  context.CancelFunc
	changed chan struct{} // the current thread changed
	wake    chan struct{} // a thread was marked dirty
	workers sync.WaitGroup

	mu     sync.Mutex
	closed bool
	dirty  []string // threads to read, oldest mark first
	// subscribed holds threads being subscribed (false) or subscribed (true).
	subscribed map[string]bool
	settled    chan struct{} // closed and replaced as a subscription ends
}

func newLink(parent context.Context, conn *Conn) *link {
	ctx, cancel := context.WithCancel(parent)
	return &link{
		conn: conn, ctx: ctx, cancel: cancel,
		changed: make(chan struct{}, 1), wake: make(chan struct{}, 1),
		subscribed: map[string]bool{}, settled: make(chan struct{}),
	}
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// spawn runs fn as a worker unless the link is closing.
func (l *link) spawn(fn func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.spawnLocked(fn)
}

func (l *link) spawnLocked(fn func()) {
	if l.closed {
		return
	}
	l.workers.Add(1)
	go func() {
		defer l.workers.Done()
		fn()
	}()
}

// spawnSubscription runs subscribe for thread unless one is running or has
// succeeded, and marks the thread dirty once it succeeds. A failed one is forgotten, so a later trigger tries again.
func (l *link) spawnSubscription(thread string, subscribe func() error, failed func(error)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, started := l.subscribed[thread]; started || thread == "" {
		return
	}
	l.subscribed[thread] = false
	l.spawnLocked(func() {
		err := subscribe()
		l.mu.Lock()
		if err == nil {
			l.subscribed[thread] = true
		} else {
			delete(l.subscribed, thread)
		}
		close(l.settled)
		l.settled = make(chan struct{})
		l.mu.Unlock()
		// Only now: a read wanted while this ran was left to this mark.
		if err == nil {
			l.markDirty(thread)
		} else if l.ctx.Err() == nil {
			failed(err)
		}
	})
}

// subscription reports on thread's: done, or else still pending, in which case
// settled is closed when some subscription ends.
func (l *link) subscription(thread string) (done, pending bool, settled <-chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	done, started := l.subscribed[thread]
	return done, started && !done, l.settled
}

func (l *link) isSubscribed(thread string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.subscribed[thread]
}

func (l *link) markDirty(thread string) {
	l.mu.Lock()
	if thread != "" && !slices.Contains(l.dirty, thread) {
		l.dirty = append(l.dirty, thread)
	}
	l.mu.Unlock()
	signal(l.wake)
}

func (l *link) nextDirty() (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.dirty) == 0 {
		return "", false
	}
	thread := l.dirty[0]
	l.dirty = l.dirty[1:]
	return thread, true
}

// close disconnects and waits for the connection's handler and workers.
func (l *link) close() {
	l.cancel()
	_ = l.conn.Close()
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
	l.workers.Wait()
}
