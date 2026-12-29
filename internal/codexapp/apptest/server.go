// Package apptest is a scriptable fake codex app-server: a websocket server on
// a unix socket that answers JSON-RPC style frames. Tests drive it through
// Handle, Notify, Request and Drop.
package apptest

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// UserAgent is what the fake reports from initialize unless a test replaces
// the handler.
const UserAgent = "leo/0.180.0 (apptest)"

// ioTimeout bounds every read or write a test waits on, so a broken client
// fails the test instead of hanging it. It is never reached on success.
const ioTimeout = 10 * time.Second

// Frame is one message on the wire.
type Frame struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *Error          `json:"error,omitempty"`
}

// Error is the error member of a reply.
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Call is one client request waiting for the script to act on it.
type Call struct {
	Frame
	peer *Peer
}

// Reply answers the call with result.
func (c Call) Reply(result any) { c.peer.send(Frame{ID: c.ID, Result: marshal(c.peer.t, result)}) }

// Fail answers the call with an error reply.
func (c Call) Fail(code int, message string) {
	c.peer.send(Frame{ID: c.ID, Error: &Error{Code: code, Message: message}})
}

// Drop closes the call's connection without answering.
func (c Call) Drop() { c.peer.Drop() }

// Peer is one connected client.
type Peer struct {
	t    testing.TB
	conn *websocket.Conn
	// Frames receives every frame the client sends, in order, after any
	// registered handler has seen it.
	Frames chan Frame
}

// Notify pushes a notification.
func (p *Peer) Notify(method string, params any) {
	p.send(Frame{Method: method, Params: marshal(p.t, params)})
}

// Request pushes a server-to-client request, such as an approval.
func (p *Peer) Request(id int, method string, params any) {
	p.send(Frame{ID: marshal(p.t, id), Method: method, Params: marshal(p.t, params)})
}

// Raw writes data as one text message.
func (p *Peer) Raw(data []byte) {
	ctx, cancel := context.WithTimeout(context.Background(), ioTimeout)
	defer cancel()
	// The client may close mid-write (oversized frames), so the error is its
	// business, not a test failure.
	_ = p.conn.Write(ctx, websocket.MessageText, data)
}

// Drop closes the connection at once, as a crashed server would.
func (p *Peer) Drop() { _ = p.conn.CloseNow() }

func (p *Peer) send(f Frame) {
	data, err := json.Marshal(f)
	if err != nil {
		p.t.Errorf("apptest: marshal frame: %v", err)
		return
	}
	p.Raw(data)
}

// Server is the fake app-server.
type Server struct {
	// Socket is the unix socket path the server listens on.
	Socket string

	t        testing.TB
	peers    chan *Peer
	mu       sync.Mutex
	handlers map[string]func(Call)
	closed   bool
	serving  sync.WaitGroup
}

// SocketDir returns a short private directory for unix sockets: t.TempDir
// can exceed macOS's 104-byte socket path limit.
func SocketDir(t testing.TB) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "cx")
	if err != nil {
		t.Fatalf("apptest: socket dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// New starts a server on a fresh socket. initialize is answered with
// UserAgent; every other call is delivered on the peer's Frames for the test
// to answer, unless Handle registered a handler.
func New(t testing.TB) *Server {
	t.Helper()
	return Listen(t, filepath.Join(SocketDir(t), "s.sock"))
}

// Listen starts a server on socket.
func Listen(t testing.TB, socket string) *Server {
	t.Helper()
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("apptest: listen: %v", err)
	}
	s := &Server{Socket: socket, t: t, peers: make(chan *Peer, 16), handlers: map[string]func(Call){}}
	s.Handle("initialize", func(c Call) { c.Reply(map[string]string{"userAgent": UserAgent}) })
	ctx, cancel := context.WithCancel(context.Background())
	hs := &http.Server{ReadHeaderTimeout: ioTimeout, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.enter() {
			return
		}
		defer s.serving.Done()
		s.serve(ctx, w, r)
	})}
	go func() {
		if err := hs.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Logf("apptest: serve: %v", err)
		}
	}()
	t.Cleanup(func() {
		cancel()
		_ = hs.Close()
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		s.serving.Wait()
	})
	return s
}

// enter counts a connection in, unless the server is already shutting down: a
// request can still arrive then, and must not race the wait for the others.
func (s *Server) enter() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.serving.Add(1)
	}
	return !s.closed
}

// Handle answers every later call to method with fn.
func (s *Server) Handle(method string, fn func(Call)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handlers[method] = fn
}

// Accept returns the next connected client.
func (s *Server) Accept() *Peer {
	s.t.Helper()
	select {
	case p := <-s.peers:
		return p
	case <-time.After(ioTimeout):
		s.t.Fatal("apptest: no client connected")
		return nil
	}
}

// Next returns the next frame from the peer that has no handler.
func (p *Peer) Next() Call {
	p.t.Helper()
	select {
	case f, ok := <-p.Frames:
		if !ok {
			p.t.Fatal("apptest: client disconnected")
		}
		return Call{Frame: f, peer: p}
	case <-time.After(ioTimeout):
		p.t.Fatal("apptest: no frame from client")
		return Call{}
	}
}

func (s *Server) serve(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		s.t.Logf("apptest: accept: %v", err)
		return
	}
	defer func() { _ = conn.CloseNow() }()
	conn.SetReadLimit(-1)
	p := &Peer{t: s.t, conn: conn, Frames: make(chan Frame, 256)}
	defer close(p.Frames)
	s.peers <- p
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var f Frame
		if err := json.Unmarshal(data, &f); err != nil {
			s.t.Errorf("apptest: bad frame from client: %v", err)
			return
		}
		s.dispatch(p, f)
	}
}

func (s *Server) dispatch(p *Peer, f Frame) {
	s.mu.Lock()
	fn := s.handlers[f.Method]
	s.mu.Unlock()
	switch {
	case fn != nil:
		fn(Call{Frame: f, peer: p})
	case f.Method == "initialized":
	default:
		p.Frames <- f
	}
}

func marshal(t testing.TB, v any) json.RawMessage {
	data, err := json.Marshal(v)
	if err != nil {
		t.Errorf("apptest: marshal: %v", err)
	}
	return data
}
