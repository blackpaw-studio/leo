package codexapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/codexapp/apptest"
)

// testTimeout bounds waits that succeed at once when the code is right.
const testTimeout = 5 * time.Second

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	t.Cleanup(cancel)
	return ctx
}

func dialFake(t *testing.T, srv *apptest.Server) (*Conn, *apptest.Peer) {
	t.Helper()
	conn, err := Dial(testContext(t), srv.Socket)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, srv.Accept()
}

func await[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(testTimeout):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

type echo struct {
	Value string `json:"value"`
}

func callAsync(ctx context.Context, conn *Conn, method string) <-chan string {
	out := make(chan string, 1)
	go func() {
		var res echo
		if err := conn.Call(ctx, method, map[string]any{}, &res); err != nil {
			out <- "error: " + err.Error()
			return
		}
		out <- res.Value
	}()
	return out
}

func TestDialInitializesAndReportsVersion(t *testing.T) {
	srv := apptest.New(t)
	params := make(chan json.RawMessage, 1)
	srv.Handle("initialize", func(c apptest.Call) {
		params <- c.Params
		c.Reply(map[string]string{"userAgent": "leo/0.181.2 (Mac OS 27.0.0; arm64) codex"})
	})

	conn, _ := dialFake(t, srv)

	if got := conn.ServerVersion(); got != "0.181.2" {
		t.Errorf("ServerVersion() = %q, want 0.181.2", got)
	}
	sent := string(await(t, params, "initialize params"))
	for _, want := range []string{`"experimentalApi":true`, `"item/agentMessage/delta"`, `"name":"leo"`} {
		if !strings.Contains(sent, want) {
			t.Errorf("initialize params %s missing %s", sent, want)
		}
	}
}

func TestCallReturnsItsOwnReplyWhenRepliesArriveOutOfOrder(t *testing.T) {
	conn, peer := dialFake(t, apptest.New(t))
	ctx := testContext(t)

	first := callAsync(ctx, conn, "first")
	a := peer.Next()
	second := callAsync(ctx, conn, "second")
	b := peer.Next()
	b.Reply(echo{Value: "for " + b.Method})
	a.Reply(echo{Value: "for " + a.Method})

	if got := await(t, first, "first call"); got != "for first" {
		t.Errorf("first = %q", got)
	}
	if got := await(t, second, "second call"); got != "for second" {
		t.Errorf("second = %q", got)
	}
}

func TestCallReturnsRPCError(t *testing.T) {
	conn, peer := dialFake(t, apptest.New(t))
	done := make(chan error, 1)
	go func() { done <- conn.Call(testContext(t), "thread/read", nil, nil) }()
	peer.Next().Fail(-32600, "no rollout found")

	err := await(t, done, "call")

	var rpc *RPCError
	if !errors.As(err, &rpc) || rpc.Code != -32600 || rpc.Message != "no rollout found" {
		t.Fatalf("err = %v, want RPCError", err)
	}
	if errors.Is(err, ErrNotSent) {
		t.Error("an error reply must not read as never written")
	}
}

func TestUnknownNotificationIsIgnored(t *testing.T) {
	conn, peer := dialFake(t, apptest.New(t))
	ctx := testContext(t)

	// No handler yet: it is buffered, then delivered on registration.
	peer.Notify("something/new", map[string]int{"n": 1})
	res := callAsync(ctx, conn, "ping")
	peer.Next().Reply(echo{Value: "pong"})
	if got := await(t, res, "call"); got != "pong" {
		t.Fatalf("call = %q", got)
	}
	seen := make(chan string, 4)
	conn.OnNotify(func(method string, _ json.RawMessage) { seen <- method })
	peer.Notify("thread/started", map[string]any{})

	for _, want := range []string{"something/new", "thread/started"} {
		if got := await(t, seen, want); got != want {
			t.Errorf("notification = %q, want %q", got, want)
		}
	}
}

func TestNotificationHandlerMayCall(t *testing.T) {
	conn, peer := dialFake(t, apptest.New(t))
	ctx := testContext(t)
	got := make(chan string, 1)
	conn.OnNotify(func(string, json.RawMessage) {
		var res echo
		if err := conn.Call(ctx, "thread/read", nil, &res); err != nil {
			res.Value = err.Error()
		}
		got <- res.Value
	})

	peer.Notify("thread/status/changed", map[string]any{})
	peer.Next().Reply(echo{Value: "read"})

	if v := await(t, got, "nested call"); v != "read" {
		t.Errorf("nested call = %q", v)
	}
}

func TestApprovalRequestGetsNoResponseFrame(t *testing.T) {
	conn, peer := dialFake(t, apptest.New(t))
	ctx := testContext(t)
	// The request reuses the id of the client's next call: it must be told
	// apart by its method.
	res := callAsync(ctx, conn, "first")
	call := peer.Next()
	var id int
	if err := json.Unmarshal(call.ID, &id); err != nil {
		t.Fatalf("call id %s: %v", call.ID, err)
	}
	peer.Request(id, "item/commandExecution/requestApproval", map[string]any{})
	peer.Request(id+1, "item/fileChange/requestApproval", map[string]any{})
	call.Reply(echo{Value: "mine"})
	if got := await(t, res, "call"); got != "mine" {
		t.Fatalf("call = %q", got)
	}

	// The socket is ordered: anything the client wrote in answer to the
	// approvals would arrive before this call.
	res = callAsync(ctx, conn, "second")
	next := peer.Next()
	if next.Method != "second" {
		t.Fatalf("client sent %+v in answer to an approval", next.Frame)
	}
	next.Reply(echo{Value: "ok"})
	await(t, res, "second call")
}

func TestOversizedFrameClosesTheConnection(t *testing.T) {
	srv := apptest.New(t)
	limits := defaultLimits()
	limits.readLimit = 1024
	conn, err := dialWith(testContext(t), srv.Socket, limits)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	peer := srv.Accept()
	done := make(chan error, 1)
	go func() { done <- conn.Call(testContext(t), "ping", nil, nil) }()
	call := peer.Next()

	call.Reply(echo{Value: string(bytes.Repeat([]byte("x"), 4096))})

	if err := await(t, done, "pending call"); !errors.Is(err, ErrClosed) {
		t.Errorf("err = %v, want ErrClosed", err)
	}
	await(t, conn.Done(), "Done")
}

func TestPendingCallsFailWhenTheServerDrops(t *testing.T) {
	conn, peer := dialFake(t, apptest.New(t))
	done := make(chan error, 2)
	for _, method := range []string{"a", "b"} {
		go func() { done <- conn.Call(testContext(t), method, nil, nil) }()
	}
	peer.Next()
	peer.Next()

	peer.Drop()

	for range 2 {
		err := await(t, done, "pending call")
		if !errors.Is(err, ErrClosed) || errors.Is(err, ErrNotSent) {
			t.Errorf("err = %v, want ErrClosed for a written call", err)
		}
	}
	await(t, conn.Done(), "Done")
	if err := conn.Call(testContext(t), "c", nil, nil); !errors.Is(err, ErrNotSent) {
		t.Errorf("call after close = %v, want ErrNotSent", err)
	}
}

func TestCallWithACancelledContextWritesNothing(t *testing.T) {
	conn, peer := dialFake(t, apptest.New(t))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := conn.Call(ctx, "never", nil, nil)

	if !errors.Is(err, ErrNotSent) || !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want ErrNotSent and Canceled", err)
	}
	res := callAsync(testContext(t), conn, "next")
	call := peer.Next()
	if call.Method != "next" {
		t.Fatalf("server saw %q", call.Method)
	}
	call.Reply(echo{})
	await(t, res, "next call")
}

func TestCancellingAWaitingCallLeavesTheConnectionUsable(t *testing.T) {
	conn, peer := dialFake(t, apptest.New(t))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- conn.Call(ctx, "slow", nil, nil) }()
	peer.Next()
	cancel()
	if err := await(t, done, "cancelled call"); !errors.Is(err, context.Canceled) || errors.Is(err, ErrNotSent) {
		t.Errorf("err = %v, want Canceled for a written call", err)
	}

	res := callAsync(testContext(t), conn, "next")
	peer.Next().Reply(echo{Value: "alive"})

	if got := await(t, res, "next call"); got != "alive" {
		t.Errorf("next = %q", got)
	}
}

func TestAReplyThatArrivedBeatsCancellation(t *testing.T) {
	conn, peer := dialFake(t, apptest.New(t))
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	handled := make(chan struct{})
	conn.OnNotify(func(string, json.RawMessage) { close(handled) })
	for range 50 { // the choice between two ready channels is random
		reply := make(chan frame, 1)
		reply <- frame{Result: json.RawMessage(`{"value":"here"}`)}
		var res echo
		cancel()
		if err := conn.await(ctx, "x", reply, &res); err != nil || res.Value != "here" {
			t.Fatalf("await = %+v, %v", res, err)
		}
	}
	peer.Notify("done", nil)
	await(t, handled, "the connection to stay usable")
}

func TestACallersDeadlineEndsAStuckWrite(t *testing.T) {
	srv := apptest.New(t)
	stalled, release := make(chan struct{}), make(chan struct{})
	// A handler runs on the server's read loop, so blocking it stops reading.
	srv.Handle("stall", func(apptest.Call) {
		close(stalled)
		<-release
	})
	t.Cleanup(func() { close(release) }) // before the server's own cleanup
	limits := defaultLimits()
	limits.rpcTimeout = time.Minute // so only the caller's deadline can end it
	conn, err := dialWith(testContext(t), srv.Socket, limits)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	go func() { _ = conn.Call(context.Background(), "stall", nil, nil) }()
	await(t, stalled, "the server to stop reading")
	// Far more than the socket buffers hold.
	big := echo{Value: strings.Repeat("x", 8<<20)}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)

	go func() { done <- conn.Call(ctx, "big", big, nil) }()

	err = await(t, done, "the stuck write to end")
	// ErrClosed: it was the write that gave up, not the wait for a reply.
	if !errors.Is(err, ErrClosed) || errors.Is(err, ErrNotSent) {
		t.Errorf("err = %v, want ErrClosed and not ErrNotSent", err)
	}
}

func TestDialFailsWhenNothingListens(t *testing.T) {
	_, err := Dial(testContext(t), apptest.SocketDir(t)+"/none.sock")
	if err == nil {
		t.Fatal("Dial succeeded with no server")
	}
}

func TestNoNotificationIsDeliveredAfterClose(t *testing.T) {
	conn, peer := dialFake(t, apptest.New(t))
	entered, release := make(chan struct{}), make(chan struct{})
	calls := make(chan string, 4)
	conn.OnNotify(func(method string, _ json.RawMessage) {
		calls <- method
		if method == "one" {
			close(entered)
			<-release
		}
	})
	peer.Notify("one", nil)
	peer.Notify("two", nil)
	await(t, entered, "handler")

	closed := make(chan struct{})
	go func() {
		_ = conn.Close()
		close(closed)
	}()
	await(t, conn.Done(), "Done")
	select {
	case <-closed:
		t.Fatal("Close returned while a handler was running")
	default:
	}
	close(release)
	await(t, closed, "Close")

	if len(calls) != 1 {
		t.Errorf("handler ran %d times, want 1", len(calls))
	}
}

// Loading a thread can take far longer than any other call.
func TestResumeThreadOutlivesTheLimitOfACall(t *testing.T) {
	srv := apptest.New(t)
	resumes := make(chan apptest.Call, 1)
	srv.Handle("thread/resume", func(c apptest.Call) { resumes <- c })
	srv.Handle("never", func(apptest.Call) {})
	conn, _ := dialFake(t, srv)
	conn.limits.rpcTimeout = 300 * time.Millisecond

	done := make(chan error, 1)
	go func() { done <- ResumeThread(testContext(t), conn, "abc", Overrides{Model: "m1"}) }()
	held := await(t, resumes, "the resume")
	// A call made after it gives up, so the resume is past the limit too.
	if err := conn.Call(testContext(t), "never", nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Call() = %v, want the limit", err)
	}
	held.Reply(map[string]any{})
	if err := await(t, done, "the resume to return"); err != nil {
		t.Fatalf("ResumeThread() = %v", err)
	}
}
