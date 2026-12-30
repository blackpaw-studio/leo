package codexhost

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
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
	serverEnv   = "CODEXHOST_FAKE_SERVER"   // "", exit, nolisten, ignore-term, {refuse,die-on,hang-on}-resume, refuse-start
	versionEnv  = "CODEXHOST_FAKE_VERSION"  // reported by initialize
	tuiEnv      = "CODEXHOST_FAKE_TUI"      // exit:N, hang, ignore-term
	announceEnv = "CODEXHOST_FAKE_ANNOUNCE" // thread the TUI starts
	sandboxEnv  = "CODEXHOST_FAKE_SANDBOX"  // a new thread's sandbox type
)

// What the fake server logs when it comes up.
const (
	serverStdout = "fake server stdout"
	serverStderr = "ERROR rmcp::transport::worker: fake server stderr"
)

// resumeRecord is a call that loads a thread, as the fake server saw it arrive.
type resumeRecord struct {
	Params    map[string]any
	Announced bool // the launch's status was already written
}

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
	fmt.Println(serverStdout)
	fmt.Fprintln(os.Stderr, serverStderr)
	s := &fakeAppServer{status: strings.TrimSuffix(argAfter(args, "--listen"), ".sock") + ".json", clients: map[*websocket.Conn]bool{}, loaded: map[string]any{}, reads: map[string]int{}}
	err = http.Serve(ln, s) // #nosec G114 -- a test fake on a private socket
	fmt.Fprintln(os.Stderr, err)
	return 1
}

// notifyOthers pushes a notification to every client but the sender.
func (s *fakeAppServer) notifyOthers(from *websocket.Conn, method string, params any) {
	for c := range s.clients {
		if c != from {
			send(c, map[string]any{"method": method, "params": params})
		}
	}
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
	loaded  map[string]any           // announced threads and their status
	reads   map[string]int           // thread/read calls, by thread
	refused string                   // a method answered with an error
	status  string                   // the launch's status file
}

type fakeParams struct {
	ThreadID string   `json:"threadId"`
	Method   string   `json:"method"` // fake/refuse
	Type     string   `json:"type"`   // fake/status
	Flags    []string `json:"flags"`  // fake/status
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
		s.recordLoad(data)
		var f struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params fakeParams      `json:"params"`
		}
		if json.Unmarshal(data, &f) != nil || f.ID == nil {
			continue
		}
		reply := map[string]any{"id": f.ID}
		if result := s.answer(conn, f.Method, f.Params); result != nil {
			reply["result"] = result
		} else {
			reply["error"] = map[string]any{"code": -32603, "message": "refused: " + f.Method}
		}
		send(conn, reply)
	}
}

// obeyResume acts out serverEnv's way with a thread/resume; false refuses it.
func obeyResume() bool {
	switch os.Getenv(serverEnv) {
	case "refuse-resume":
		return false
	case "die-on-resume":
		os.Exit(3)
	case "hang-on-resume":
		sleepForever()
	}
	return true
}

// recordLoad notes a thread/start or thread/resume before it is answered.
func (s *fakeAppServer) recordLoad(data []byte) {
	var f struct {
		Method string
		Params map[string]any
	}
	name, ok := "", false
	if json.Unmarshal(data, &f) == nil {
		name, ok = map[string]string{"thread/start": "start", "thread/resume": "resume"}[f.Method]
	}
	if !ok {
		return
	}
	_, err := os.Stat(strings.TrimPrefix(s.status, "unix://"))
	record, _ := json.Marshal(resumeRecord{Params: f.Params, Announced: err == nil})
	path := filepath.Join(os.Getenv(fakeDirEnv), name+".json")
	_ = os.WriteFile(path+".tmp", record, 0o600)
	_ = os.Rename(path+".tmp", path)
}

// answer returns the result of a call, or nil for an error reply.
func (s *fakeAppServer) answer(from *websocket.Conn, method string, p fakeParams) any {
	if method == "thread/resume" && !obeyResume() {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if method == s.refused {
		return nil
	}
	switch method {
	case "initialize":
		s.clients[from] = true
		version := os.Getenv(versionEnv)
		if version == "" {
			version = "0.180.0"
		}
		return map[string]string{"userAgent": "leo/" + version + " (fake)"}
	case "thread/start":
		if os.Getenv(serverEnv) == "refuse-start" {
			return nil
		}
		sandbox := cmp.Or(os.Getenv(sandboxEnv), "workspaceWrite")
		return map[string]any{"thread": map[string]any{"id": "defaults"}, "sandbox": map[string]any{"type": sandbox}}
	case "fake/announce":
		s.loaded[p.ThreadID] = map[string]any{"type": "idle"}
		s.notifyOthers(from, "thread/started", map[string]any{"thread": map[string]any{"id": p.ThreadID}})
	case "fake/status":
		status := map[string]any{"type": p.Type, "activeFlags": p.Flags}
		if _, ok := s.loaded[p.ThreadID]; ok {
			s.loaded[p.ThreadID] = status
		}
		s.notifyOthers(from, "thread/status/changed", map[string]any{"threadId": p.ThreadID, "status": status})
	case "thread/loaded/list":
		return map[string]any{"data": slices.Collect(maps.Keys(s.loaded))}
	case "thread/read":
		s.reads[p.ThreadID]++
		status, loaded := s.loaded[p.ThreadID]
		// A thread never announced stands for one that is not on screen.
		return map[string]any{"thread": map[string]any{"id": p.ThreadID, "status": status, "ephemeral": !loaded}}
	case "fake/reads":
		return map[string]int{"count": s.reads[p.ThreadID]}
	case "fake/refuse":
		s.refused = p.Method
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
