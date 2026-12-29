package codexhost

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/blackpaw-studio/leo/internal/codexapp"
	"github.com/blackpaw-studio/leo/internal/testenv"
	"github.com/coder/websocket"
)

// The test binary re-executed with fakeEnv set stands in for codex: the
// app-server when its first argument says so, the TUI otherwise.
const (
	fakeEnv     = "CODEXHOST_FAKE"
	fakeDirEnv  = "CODEXHOST_FAKE_DIR"      // where each role records its argv
	serverEnv   = "CODEXHOST_FAKE_SERVER"   // "", exit, nolisten, ignore-term
	versionEnv  = "CODEXHOST_FAKE_VERSION"  // reported by initialize
	tuiEnv      = "CODEXHOST_FAKE_TUI"      // exit:N, hang, ignore-term
	announceEnv = "CODEXHOST_FAKE_ANNOUNCE" // thread the TUI starts
)

func TestMain(m *testing.M) {
	if os.Getenv(fakeEnv) != "" {
		os.Exit(fakeCodex(os.Args[1:]))
	}
	os.Exit(testenv.Main(m))
}

func fakeCodex(args []string) int {
	role := "tui"
	if len(args) > 0 && args[0] == "app-server" {
		role = "server"
	}
	recordInvocation(role, args)
	if role == "server" {
		return fakeServer(args)
	}
	return fakeTUI(args)
}

type invocation struct {
	Args []string
	Dir  string
}

func recordInvocation(role string, args []string) {
	dir, _ := os.Getwd()
	data, _ := json.Marshal(invocation{Args: args, Dir: dir})
	_ = os.WriteFile(filepath.Join(os.Getenv(fakeDirEnv), role+".json"), data, 0o600)
}

func argAfter(args []string, flag string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

func block() { select {} }

func fakeServer(args []string) int {
	switch os.Getenv(serverEnv) {
	case "exit":
		fmt.Fprintln(os.Stderr, "error: unrecognized subcommand 'app-server'")
		return 2
	case "nolisten":
		signal.Reset(syscall.SIGTERM)
		sleepForever()
	case "ignore-term":
		signal.Ignore(syscall.SIGTERM)
	}
	ln, err := net.Listen("unix", strings.TrimPrefix(argAfter(args, "--listen"), "unix://"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	s := &fakeAppServer{clients: map[*websocket.Conn]bool{}}
	err = http.Serve(ln, s) // #nosec G114 -- a test fake on a private socket
	fmt.Fprintln(os.Stderr, err)
	return 1
}

// sleepForever blocks without tripping the runtime's deadlock detector.
func sleepForever() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGUSR2)
	<-ch
	block()
}

type fakeAppServer struct {
	mu      sync.Mutex
	clients map[*websocket.Conn]bool // initialized connections
}

func (s *fakeAppServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() {
		s.mu.Lock()
		delete(s.clients, conn)
		s.mu.Unlock()
		_ = conn.CloseNow()
	}()
	for {
		_, data, err := conn.Read(context.Background())
		if err != nil {
			return
		}
		var f struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				ThreadID string `json:"threadId"`
			} `json:"params"`
		}
		if json.Unmarshal(data, &f) != nil || f.ID == nil {
			continue
		}
		send(conn, map[string]any{"id": f.ID, "result": s.answer(conn, f.Method, f.Params.ThreadID)})
	}
}

func (s *fakeAppServer) answer(from *websocket.Conn, method, thread string) any {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch method {
	case "initialize":
		s.clients[from] = true
		version := os.Getenv(versionEnv)
		if version == "" {
			version = "0.180.0"
		}
		return map[string]string{"userAgent": "leo/" + version + " (fake)"}
	case "fake/announce":
		for c := range s.clients {
			if c != from {
				send(c, map[string]any{"method": "thread/started",
					"params": map[string]any{"thread": map[string]any{"id": thread}}})
			}
		}
	case "fake/drop":
		for c := range s.clients {
			if c != from {
				delete(s.clients, c)
				_ = c.CloseNow()
			}
		}
	case "fake/clients":
		return map[string]int{"others": len(s.clients) - 1}
	}
	return map[string]any{}
}

func send(conn *websocket.Conn, v any) {
	data, _ := json.Marshal(v)
	_ = conn.Write(context.Background(), websocket.MessageText, data)
}

func fakeTUI(args []string) int {
	mode := os.Getenv(tuiEnv)
	if mode == "ignore-term" {
		signal.Ignore(syscall.SIGTERM)
	}
	if thread := os.Getenv(announceEnv); thread != "" {
		socket := strings.TrimPrefix(argAfter(args, "--remote"), "unix://")
		conn, err := codexapp.Dial(context.Background(), socket)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer func() { _ = conn.Close() }()
		if err := conn.Call(context.Background(), "fake/announce", map[string]string{"threadId": thread}, nil); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	_ = os.WriteFile(filepath.Join(os.Getenv(fakeDirEnv), "tui.ready"), nil, 0o600)
	if code, ok := strings.CutPrefix(mode, "exit:"); ok {
		n, _ := strconv.Atoi(code)
		return n
	}
	sleepForever()
	return 0
}
