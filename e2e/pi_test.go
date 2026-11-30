//go:build e2e

package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/consult"
)

// The pi e2e runs the real pi (skipped when it is missing or older than
// 1.7.0) against fakeOpenAI, an OpenAI-compatible provider configured in a
// throwaway agent dir. Only the template or task env points
// PI_CODING_AGENT_DIR there; the daemon's own points at an empty decoy (never
// the user's ~/.pi/agent), so pi finds its model only when leo's overlay
// links the launch env's agent dir. pi runs with PI_OFFLINE=1 so it never
// downloads fd or rg.

const piE2EModel = "fake/echo"

var piMinE2EVersion = [3]int{1, 7, 0}

// fakeOpenAI answers pi's chat-completions calls. Each reply names the last
// MARK-<id> in the request, so a test can tell which prompt it answered.
type fakeOpenAI struct {
	srv    *httptest.Server
	mu     sync.Mutex
	bodies []string
}

func startFakeOpenAI(t *testing.T) *fakeOpenAI {
	t.Helper()
	f := &fakeOpenAI{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeOpenAI) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if strings.HasSuffix(r.URL.Path, "/models") {
		writeJSON(w, map[string]any{"object": "list", "data": []map[string]any{{"id": "echo"}}})
		return
	}
	if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
		http.NotFound(w, r)
		return
	}
	f.mu.Lock()
	f.bodies = append(f.bodies, string(body))
	f.mu.Unlock()
	text := "PI-REPLY"
	if marks := agyMarkPattern.FindAllString(string(body), -1); len(marks) > 0 {
		text += " " + marks[len(marks)-1]
	}
	w.Header().Set("Content-Type", "text/event-stream")
	for _, chunk := range []map[string]any{
		{"choices": []map[string]any{{"index": 0, "delta": map[string]any{"role": "assistant", "content": text}, "finish_reason": nil}}},
		{"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}, "usage": map[string]any{"prompt_tokens": 11, "completion_tokens": 7, "total_tokens": 18}},
	} {
		chunk["id"], chunk["object"], chunk["model"] = "c1", "chat.completion.chunk", "echo"
		data, _ := json.Marshal(chunk)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
}

func (f *fakeOpenAI) sawAll(want ...string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, b := range f.bodies {
		if containsAll(b, want) {
			return true
		}
	}
	return false
}

func (f *fakeOpenAI) waitFor(t *testing.T, timeout time.Duration, output func() string, want ...string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !f.sawAll(want...) {
		if time.Now().After(deadline) {
			t.Fatalf("no model request carried %q\noutput:\n%s", want, output())
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func requirePi(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("pi"); err != nil {
		t.Skip("pi not on PATH")
	}
	out, err := exec.Command("pi", "--version").Output()
	if err != nil {
		t.Skipf("pi --version failed: %v", err)
	}
	var got [3]int
	for i, part := range strings.SplitN(strings.TrimSpace(string(out)), ".", 3) {
		got[i], _ = strconv.Atoi(part)
	}
	for i := range got {
		if got[i] != piMinE2EVersion[i] {
			if got[i] < piMinE2EVersion[i] {
				t.Skipf("pi %s is older than 1.7.0", strings.TrimSpace(string(out)))
			}
			break
		}
	}
}

// piAgentDir is a throwaway pi agent dir whose only provider is fake.
func piAgentDir(t *testing.T, fake *fakeOpenAI) string {
	t.Helper()
	dir := mkTempE2EDir(t, "leo-e2e-pi-agent-*")
	models := fmt.Sprintf(`{"providers":{"fake":{"baseUrl":"%s/v1","api":"openai-completions","apiKey":"e2e-key","models":[{"id":"echo","name":"echo","reasoning":false,"input":["text"],"cost":{"input":1,"output":2,"cacheRead":0,"cacheWrite":0},"contextWindow":8000,"maxTokens":512}]}}}`, fake.srv.URL)
	for name, content := range map[string]string{
		"models.json":   models,
		"auth.json":     "{}",
		"settings.json": `{"lastChangelogVersion":"1.7.0"}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// piEnvYAML is the env block (at indent) for a pi template or task.
func piEnvYAML(indent, agentDir, home string) string {
	return fmt.Sprintf("%senv:\n%s  HOME: %s\n%s  PI_CODING_AGENT_DIR: %s\n%s  PI_OFFLINE: \"1\"\n",
		indent, indent, home, indent, agentDir, indent)
}

// cleanupPiOverlay removes a launch's overlay from the real cache dir the
// daemon (running under the user's HOME) wrote it to.
func cleanupPiOverlay(t *testing.T, identity func() string) {
	t.Helper()
	t.Cleanup(func() {
		cache, err := os.UserCacheDir()
		if err != nil || identity() == "" {
			return
		}
		// Overlay names carry a hash of the agent dir they link.
		matches, _ := filepath.Glob(filepath.Join(cache, "leo", "pi", "overlays", identity()+"-*"))
		for _, dir := range matches {
			_ = os.RemoveAll(dir)
		}
	})
}

// piDecoyAgentDir is the daemon's own PI_CODING_AGENT_DIR: empty, so a
// launch that linked it instead of its env's agent dir finds no model.
func piDecoyAgentDir(t *testing.T) string {
	t.Helper()
	return mkTempE2EDir(t, "leo-e2e-pi-decoy-*")
}

func TestPiOneshotTask(t *testing.T) {
	requirePi(t)
	fake := startFakeOpenAI(t)
	agentDir := piAgentDir(t, fake)
	home := mkTempE2EDir(t, "leo-e2e-pi-home-*")
	ws := mkTempE2EDir(t, "leo-e2e-pi-task-*")
	cleanupPiOverlay(t, func() string { return "task-pitask" })
	cfg := fmt.Sprintf("defaults:\n  harness: pi\n  model: %s\ntasks:\n  pitask:\n    workspace: %s\n    schedule: \"0 9 * * *\"\n    prompt_file: prompts/T.md\n    enabled: true\n%s",
		piE2EModel, ws, piEnvYAML("    ", agentDir, home))
	cfgPath := filepath.Join(ws, "leo.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "prompts", "T.md"), []byte("Report MARK-task1.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := runLeo(t, ws, []string{"PI_CODING_AGENT_DIR=" + piDecoyAgentDir(t)}, "run", "pitask", "-c", cfgPath)
	if code != 0 {
		t.Fatalf("leo run exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	if !fake.sawAll("MARK-task1") {
		t.Fatal("pi never sent the task prompt to the model")
	}
	if !fake.sawAll("MARK-task1", "leo_skill") {
		t.Fatal("leo's system context never reached the model")
	}
	if !fake.sawAll("MARK-task1", "mcp__leo__") {
		t.Fatal("leo's MCP tools (from the overlay mcp.json) were not declared to the model")
	}
}

// postWeb POSTs to a /web route with the API token, returning the status.
func (s *interactiveE2E) postWeb(t *testing.T, path string, body any) (int, string) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d%s", s.port, path), bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 2 * time.Minute}).Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

func TestPiAgentResumesItsSessionAfterRestart(t *testing.T) {
	requirePi(t)
	fake := startFakeOpenAI(t)
	agentDir := piAgentDir(t, fake)
	home := mkTempE2EDir(t, "leo-e2e-pi-home-*")
	cleanupPiOverlay(t, func() string { return "agent-pi-e2e" })
	s := newInteractiveE2EWithOptions(t, interactiveOptions{
		daemonEnv: []string{"PI_CODING_AGENT_DIR=" + piDecoyAgentDir(t)},
		extraConfig: func(ws string) string {
			return fmt.Sprintf("  piagent:\n    harness: pi\n    model: %s\n    workspace: %s\n%s", piE2EModel, ws, piEnvYAML("    ", agentDir, home))
		},
	})
	var out map[string]any
	s.request(t, http.MethodPost, "/api/agent/spawn", map[string]string{"template": "piagent", "name": "pi-e2e", "prompt": "hello MARK-agent1"}, &out)
	fake.waitFor(t, 90*time.Second, s.output.String, "MARK-agent1")
	id := pollAgentstoreSessionID(t, s.ws, "pi-e2e", 60*time.Second)
	if !regexp.MustCompile(`^[0-9a-f-]{36}$`).MatchString(id) {
		t.Fatalf("stored session id %q is not a pi session id", id)
	}

	s.request(t, http.MethodPost, "/api/agent/stop", map[string]string{"name": "pi-e2e"}, nil)
	s.request(t, http.MethodPost, "/api/agent/start", map[string]string{"name": "pi-e2e"}, nil)
	deadline := time.Now().Add(90 * time.Second)
	for {
		code, body := s.postWeb(t, "/web/agent/pi-e2e/message", map[string]string{"text": "again MARK-agent2"})
		if code/100 == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("message after restart: status=%d %s\nservice output:\n%s", code, body, s.output.String())
		}
		time.Sleep(time.Second)
	}
	// The resumed session carries the first exchange into the next request.
	fake.waitFor(t, 90*time.Second, s.output.String, "MARK-agent1", "MARK-agent2")
	if again := pollAgentstoreSessionID(t, s.ws, "pi-e2e", 10*time.Second); again != id {
		t.Fatalf("session after restart = %q, want %q", again, id)
	}
}

func TestPiInteractiveDispatchReopens(t *testing.T) {
	requirePi(t)
	fake := startFakeOpenAI(t)
	agentDir := piAgentDir(t, fake)
	home := mkTempE2EDir(t, "leo-e2e-pi-home-*")
	var repo, dispatchID string
	cleanupPiOverlay(t, func() string { return "dispatch-" + dispatchID })
	s := newInteractiveE2EWithOptions(t, interactiveOptions{
		daemonEnv: []string{"PI_CODING_AGENT_DIR=" + piDecoyAgentDir(t)},
		extraConfig: func(ws string) string {
			repo = filepath.Join(ws, "repo")
			return fmt.Sprintf("  pidispatch:\n    harness: pi\n    model: %s\n    workspace: %s\n%s", piE2EModel, repo, piEnvYAML("    ", agentDir, home))
		},
		beforeStart: func(string) { initE2ERepo(t, repo) },
	})
	var started consult.Started
	s.request(t, http.MethodPost, "/api/dispatch", map[string]any{"template": "pidispatch", "prompt": "first MARK-d1", "cwd": repo, "mode": "interactive", "isolation": "worktree"}, &started)
	dispatchID = started.ID
	first := s.waitTurn(t, started.ID+"#1", 90*time.Second)
	if first.Outcome != consult.TurnFinished || first.Text != "PI-REPLY MARK-d1" {
		t.Fatalf("opening turn = %+v", first)
	}
	parked := s.waitForParked(t, started.ID)
	if parked.SessionID == "" {
		t.Fatal("the parked dispatch has no session id")
	}

	sent := s.send(t, started.ID, "second MARK-d2")
	second := s.waitTurn(t, sent.TurnID, 90*time.Second)
	if second.Outcome != consult.TurnFinished || second.Text != "PI-REPLY MARK-d2" {
		t.Fatalf("reopened turn = %+v", second)
	}
	if !fake.sawAll("MARK-d1", "MARK-d2") {
		t.Fatal("the reopened turn did not continue the first session")
	}
	if again := s.waitForParked(t, started.ID); again.SessionID != parked.SessionID {
		t.Fatalf("session after reopen = %q, want %q", again.SessionID, parked.SessionID)
	}
}
