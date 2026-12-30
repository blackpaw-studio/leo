package codexapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// limits bounds one connection.
type limits struct {
	rpcTimeout time.Duration // write plus reply of one call
	readLimit  int64         // largest frame accepted
	maxQueued  int           // notifications waiting for the handler
}

func defaultLimits() limits {
	return limits{rpcTimeout: 10 * time.Second, readLimit: 64 << 20, maxQueued: 4096}
}

var errNotificationOverflow = errors.New("notification backlog overflowed")

type notification struct {
	method string
	params json.RawMessage
}

// Conn is one initialized client connection to an app-server. It is safe for
// concurrent use.
//
// It never answers a server-to-client request, not even with an error: those
// are approvals, and the TUI attached to the same server answers them.
//
// A Conn does not reconnect. Watch Done and dial again.
type Conn struct {
	ws      *websocket.Conn
	limits  limits
	version string

	ctx    context.Context // ends when the connection does
	cancel context.CancelFunc
	wake   chan struct{} // the notification queue or handler changed
	stop   chan struct{} // closed by Close
	loops  sync.WaitGroup

	stopOnce sync.Once

	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan frame
	cause   error // why the connection ended; nil while it is up
	handler func(method string, raw json.RawMessage)
	queue   []notification
}

// Dial connects to the app-server listening on socket and completes the
// initialize handshake. ctx bounds the dial and handshake only.
//
// The caller must Close the Conn, including after Done.
func Dial(ctx context.Context, socket string) (*Conn, error) {
	return dialWith(ctx, socket, defaultLimits())
}

func dialWith(ctx context.Context, socket string, lim limits) (*Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, lim.rpcTimeout)
	defer cancel()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}}
	// The response body is the upgraded connection itself; closing the
	// websocket closes it.
	ws, _, err := websocket.Dial(ctx, "ws://localhost/", //nolint:bodyclose
		&websocket.DialOptions{HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		return nil, fmt.Errorf("codexapp: dial %s: %w", socket, err)
	}
	ws.SetReadLimit(lim.readLimit)
	c := newConn(ws, lim)
	if err := c.initialize(ctx); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("codexapp: initialize %s: %w", socket, err)
	}
	return c, nil
}

func newConn(ws *websocket.Conn, lim limits) *Conn {
	ctx, cancel := context.WithCancel(context.Background())
	c := &Conn{
		ws: ws, limits: lim, ctx: ctx, cancel: cancel,
		wake: make(chan struct{}, 1), stop: make(chan struct{}),
		pending: map[int64]chan frame{},
	}
	c.loops.Add(2)
	go c.readLoop()
	go c.notifyLoop()
	return c
}

func (c *Conn) initialize(ctx context.Context) error {
	var res struct {
		UserAgent string `json:"userAgent"`
	}
	if err := c.Call(ctx, "initialize", initializeParams(), &res); err != nil {
		return err
	}
	c.version = versionFromUserAgent(res.UserAgent)
	return c.write(ctx, request{Method: "initialized"})
}

// ServerVersion is the codex version the server reported, such as "0.180.0",
// or "" when it could not be read.
func (c *Conn) ServerVersion() string { return c.version }

// Done is closed when the connection ends, whether the server dropped it or
// Close was called.
func (c *Conn) Done() <-chan struct{} { return c.ctx.Done() }

// Err is why the connection ended, wrapping ErrClosed, or nil while it is up.
func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cause
}

// OnNotify sets the handler for server notifications. Those received since
// Dial are held and delivered first, in order.
//
// The handler runs on one goroutine, one notification at a time, and may Call.
// It must not Close the Conn: Close waits for it.
func (c *Conn) OnNotify(handler func(method string, raw json.RawMessage)) {
	c.mu.Lock()
	c.handler = handler
	c.mu.Unlock()
	c.wakeNotifier()
}

// Close ends the connection. No handler runs after it returns.
func (c *Conn) Close() error {
	c.stopOnce.Do(func() { close(c.stop) })
	c.fail(errors.New("closed by client"))
	c.loops.Wait()
	return nil
}

// Call sends method and waits for its reply, decoding the result into out
// unless out is nil. Nil params are sent as an empty object.
//
// An error reply is a *RPCError. An error wrapping ErrNotSent means nothing
// was written. Any other error leaves it unknown whether the server acted.
// Cancelling ctx stops the wait and leaves the connection open.
func (c *Conn) Call(ctx context.Context, method string, params, out any) error {
	limited, cancel := context.WithTimeout(ctx, c.limits.rpcTimeout)
	defer cancel()
	return c.CallUntil(limited, method, params, out)
}

// CallUntil is Call with ctx alone bounding the wait for the reply, for a
// request that can rightly take longer than the limit on a call.
func (c *Conn) CallUntil(ctx context.Context, method string, params, out any) error {
	if ctx.Err() != nil {
		return fmt.Errorf("codexapp: %s: %w: %w", method, ErrNotSent, context.Cause(ctx))
	}
	if params == nil {
		params = struct{}{}
	}
	id, reply, err := c.register()
	if err != nil {
		return fmt.Errorf("codexapp: %s: %w: %w", method, ErrNotSent, err)
	}
	defer c.unregister(id)
	if err := c.write(ctx, request{ID: &id, Method: method, Params: params}); err != nil {
		return fmt.Errorf("codexapp: %s: %w", method, err)
	}
	return c.await(ctx, method, reply, out)
}

// await waits for the reply to one written call. One that has arrived wins
// over ctx or the connection ending at the same time: it is what happened.
func (c *Conn) await(ctx context.Context, method string, reply <-chan frame, out any) error {
	var ended error
	select {
	case f := <-reply:
		return decodeReply(method, f, out)
	case <-ctx.Done():
		ended = fmt.Errorf("waiting for reply: %w", context.Cause(ctx))
	case <-c.Done():
		ended = c.Err()
	}
	select {
	case f := <-reply:
		return decodeReply(method, f, out)
	default:
		return fmt.Errorf("codexapp: %s: %w", method, ended)
	}
}

func decodeReply(method string, f frame, out any) error {
	if f.Error != nil {
		return &RPCError{Method: method, Code: f.Error.Code, Message: f.Error.Message}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(f.Result, out); err != nil {
		return fmt.Errorf("codexapp: %s: decode result: %w", method, err)
	}
	return nil
}

// write sends one frame. The caller's deadline bounds it, but cancelling the
// caller does not: cancelling a websocket write tears the connection down.
func (c *Conn) write(caller context.Context, req request) error {
	data, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("%w: encode: %w", ErrNotSent, err)
	}
	ctx, cancel := context.WithTimeout(c.ctx, c.limits.rpcTimeout)
	defer cancel()
	defer context.AfterFunc(caller, func() {
		if errors.Is(context.Cause(caller), context.DeadlineExceeded) {
			cancel()
		}
	})()
	if err := c.ws.Write(ctx, websocket.MessageText, data); err != nil {
		c.fail(fmt.Errorf("write: %w", err))
		return fmt.Errorf("write: %w: %w", ErrClosed, err)
	}
	return nil
}

func (c *Conn) register() (int64, chan frame, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cause != nil {
		return 0, nil, c.cause
	}
	c.nextID++
	reply := make(chan frame, 1)
	c.pending[c.nextID] = reply
	return c.nextID, reply, nil
}

func (c *Conn) unregister(id int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.pending, id)
}

// fail ends the connection once, recording the first cause.
func (c *Conn) fail(cause error) {
	c.mu.Lock()
	first := c.cause == nil
	if first {
		c.cause = fmt.Errorf("%w: %w", ErrClosed, cause)
	}
	c.mu.Unlock()
	if !first {
		return
	}
	c.cancel()
	// The connection is being abandoned; there is nothing to do with an error.
	_ = c.ws.CloseNow()
}

func (c *Conn) readLoop() {
	defer c.loops.Done()
	for {
		_, data, err := c.ws.Read(c.ctx)
		if err != nil {
			c.fail(fmt.Errorf("read: %w", err))
			return
		}
		var f frame
		if err := json.Unmarshal(data, &f); err != nil {
			c.fail(fmt.Errorf("bad frame: %w", err))
			return
		}
		c.route(f)
	}
}

func (c *Conn) route(f frame) {
	switch {
	case f.Method != "" && f.ID != nil:
		// A server-to-client request: the TUI answers it.
	case f.Method != "":
		c.enqueue(notification{method: f.Method, params: f.Params})
	default:
		c.deliver(f)
	}
}

func (c *Conn) deliver(f frame) {
	id, err := strconv.ParseInt(string(f.ID), 10, 64)
	if err != nil {
		return // not an id this client issued
	}
	c.mu.Lock()
	reply := c.pending[id]
	delete(c.pending, id)
	c.mu.Unlock()
	if reply != nil {
		reply <- f
	}
}

func (c *Conn) enqueue(n notification) {
	c.mu.Lock()
	full := len(c.queue) >= c.limits.maxQueued
	if !full {
		c.queue = append(c.queue, n)
	}
	c.mu.Unlock()
	if full {
		c.fail(errNotificationOverflow)
		return
	}
	c.wakeNotifier()
}

func (c *Conn) wakeNotifier() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// notifyLoop hands queued notifications to the handler, off the read loop so
// that a handler can Call. It outlives a dropped connection, to deliver what
// was already received, and ends on Close.
func (c *Conn) notifyLoop() {
	defer c.loops.Done()
	for {
		select {
		case <-c.stop:
			return
		default:
		}
		if handler, n, ok := c.dequeue(); ok {
			handler(n.method, n.params)
			continue
		}
		select {
		case <-c.stop:
			return
		case <-c.wake:
		}
	}
}

func (c *Conn) dequeue() (func(string, json.RawMessage), notification, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.handler == nil || len(c.queue) == 0 {
		return nil, notification{}, false
	}
	n := c.queue[0]
	c.queue = c.queue[1:]
	return c.handler, n, true
}
