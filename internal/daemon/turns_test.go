package daemon

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/git/gittest"
	"github.com/blackpaw-studio/leo/internal/harness"
	"github.com/blackpaw-studio/leo/internal/observe"
	"github.com/blackpaw-studio/leo/internal/turns"
	"github.com/blackpaw-studio/leo/internal/web"
)

// oneAgent is an agent service that knows a single live claude, "alpha".
type oneAgent struct{ web.AgentService }

func (oneAgent) ResolveHandle(name string) (string, harness.SessionHandle, bool) {
	return "claude", harness.SessionHandle{Name: name}, name == "alpha"
}

type turnWorkspace string

func (w turnWorkspace) Lookup(name string) (turns.AgentInfo, bool, error) {
	return turns.AgentInfo{Workspace: string(w), Harness: "claude", Enabled: true}, name == "alpha", nil
}

// turnsDaemon is a real daemon with web on and turn snapshots over repo.
type turnsDaemon struct {
	t     *testing.T
	s     *Server
	repo  string
	host  string
	token string
}

func newTurnsDaemon(t *testing.T) *turnsDaemon {
	t.Helper()
	repo := gittest.NewRepo(t)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "leo.yaml")
	port := freeTCPPort(t)
	yaml := fmt.Sprintf("web:\n  enabled: true\n  port: %d\n", port)
	if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	s := New(tmpSockPath(t, "t.sock"), cfgPath, nil)
	attention := observe.NewAttentionStore(nil)
	attention.RegisterToken("tok", "alpha")
	s.SetAttention(attention)
	s.SetTurns(turns.New(turns.Options{
		Runner: turns.ExecRunner{}, Agents: turnWorkspace(repo), Publisher: observe.NewBus(), Budget: time.Minute, Logf: t.Logf,
	}))
	if err := s.StartWeb(cfg, oneAgent{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.webServer.Shutdown() })
	token, err := os.ReadFile(filepath.Join(dir, "state", "api.token"))
	if err != nil {
		t.Fatal(err)
	}
	return &turnsDaemon{t: t, s: s, repo: repo, host: fmt.Sprintf("127.0.0.1:%d", port), token: strings.TrimSpace(string(token))}
}

func (d *turnsDaemon) do(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Host = d.host
	req.Header.Set("Authorization", "Bearer "+d.token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func (d *turnsDaemon) hook(payload string) {
	d.t.Helper()
	if w := d.do(d.s.webServer.Handler(), http.MethodPost, "/api/agent/hook", `{"token":"tok","payload":`+payload+`}`); w.Code != http.StatusOK {
		d.t.Fatalf("hook = %d %s", w.Code, w.Body)
	}
}

func (d *turnsDaemon) refs() string {
	d.t.Helper()
	return strings.ReplaceAll(gittest.Run(d.t, d.repo, "for-each-ref", "--format=%(refname:lstrip=3)", "refs/leo/turns"), "\n", " ")
}

// A submit is held until its base snapshot exists, an accepted Stop outlives a
// shutdown, and the socket and web routes answer alike.
func TestTurnHooksRecordSnapshots(t *testing.T) {
	d := newTurnsDaemon(t)

	d.hook(`{"hook_event_name":"UserPromptSubmit","prompt":"do it","prompt_id":"p1"}`)
	if got := d.refs(); got != "alpha/1/base" {
		t.Fatalf("refs when the submit returns = %q, want the base", got)
	}
	d.hook(`{"hook_event_name":"UserPromptSubmit","prompt":"queued","prompt_id":"p1"}`)
	gittest.Write(t, filepath.Join(d.repo, "a.txt"), "edited\n")
	d.hook(`{"hook_event_name":"Stop"}`)
	d.s.closeTurns()
	if got := d.refs(); got != "alpha/1/base alpha/1/end" {
		t.Fatalf("refs after shutdown = %q, want base and end", got)
	}

	const path = "/api/v1/agents/alpha/turns"
	for _, r := range [][3]string{
		{"GET", path, `"undoable":true`},
		{"GET", path + "/1/diff", `"path":"a.txt"`},
		{"POST", path + "/9/undo", `"code":"not_found"`},
		{"GET", "/api/v1/agents/nobody/turns", `"code":"not_found"`},
	} {
		socket, webResp := d.do(d.s.Handler(), r[0], r[1], ""), d.do(d.s.webServer.Handler(), r[0], r[1], "")
		if socket.Code != webResp.Code || socket.Body.String() != webResp.Body.String() {
			t.Errorf("%s %s differs:\n socket %d %s\n web    %d %s", r[0], r[1], socket.Code, socket.Body, webResp.Code, webResp.Body)
		}
		if !strings.Contains(socket.Body.String(), r[2]) {
			t.Errorf("%s %s = %s, want %s", r[0], r[1], socket.Body, r[2])
		}
	}
	if w := d.do(d.s.Handler(), "POST", path+"/1/undo", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"undone":true`) {
		t.Errorf("socket undo = %d %s", w.Code, w.Body)
	}
	if b, _ := os.ReadFile(filepath.Join(d.repo, "a.txt")); string(b) != "a\n" {
		t.Errorf("a.txt after undo = %q", b)
	}
}

func TestTurnRoutesWithoutService(t *testing.T) {
	s := New(tmpSockPath(t, "n.sock"), filepath.Join(t.TempDir(), "leo.yaml"), nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/agents/alpha/turns", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
}
