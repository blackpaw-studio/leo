//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/consult"
)

// The antigravity e2e runs the real agy (skipped when it is not on PATH)
// against fakeGemini, in a throwaway HOME pre-seeded past agy's first-run
// screens. API-key mode needs no sign-in (Step 1 check 1a), so nothing here
// touches the user's ~/.gemini.

const agyE2EModel = "gemini-3.1-pro-low"

var agyMarkPattern = regexp.MustCompile(`MARK-[A-Za-z0-9]+`)

// fakeGemini answers agy's Gemini API calls. Each reply names the last
// MARK-<id> in the request, so a test can tell which prompt it answered.
type fakeGemini struct {
	srv    *httptest.Server
	mu     sync.Mutex
	bodies []string
}

func startFakeGemini(t *testing.T) *fakeGemini {
	t.Helper()
	f := &fakeGemini{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGemini) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if r.Method == http.MethodGet {
		writeJSON(w, map[string]any{"models": []map[string]any{{"name": "models/" + agyE2EModel, "supportedGenerationMethods": []string{"generateContent"}}}})
		return
	}
	f.mu.Lock()
	f.bodies = append(f.bodies, string(body))
	f.mu.Unlock()
	switch {
	case strings.Contains(r.URL.Path, ":countTokens"):
		writeJSON(w, map[string]any{"totalTokens": 11})
	case strings.Contains(r.URL.Path, ":streamGenerateContent"):
		data, _ := json.Marshal(geminiReply(string(body)))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: %s\r\n\r\n", data)
	case strings.Contains(r.URL.Path, ":generateContent"):
		writeJSON(w, geminiReply(string(body)))
	default:
		http.NotFound(w, r)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func geminiReply(body string) map[string]any {
	text := "AGY-REPLY"
	if marks := agyMarkPattern.FindAllString(body, -1); len(marks) > 0 {
		text += " " + marks[len(marks)-1]
	}
	return map[string]any{
		"candidates":    []map[string]any{{"content": map[string]any{"role": "model", "parts": []map[string]any{{"text": text}}}, "finishReason": "STOP", "index": 0}},
		"usageMetadata": map[string]any{"promptTokenCount": 11, "candidatesTokenCount": 7, "totalTokenCount": 18},
	}
}

// sawAll reports whether one request body carries every want.
func (f *fakeGemini) sawAll(want ...string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, b := range f.bodies {
		if containsAll(b, want) {
			return true
		}
	}
	return false
}

func containsAll(s string, subs []string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
}

func requireAgy(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("agy"); err != nil {
		t.Skip("agy not on PATH")
	}
}

// agyHome is a throwaway HOME in API-key mode with agy's onboarding done.
func agyHome(t *testing.T) string {
	t.Helper()
	home := mkTempE2EDir(t, "leo-e2e-agy-home-*")
	files := map[string]string{
		".gemini/antigravity-cli/settings.json":         `{"modelProvider":"gemini"}`,
		".gemini/antigravity-cli/cache/onboarding.json": `{"consumerOnboardingComplete":true,"enterpriseOnboardingComplete":false,"onboardingComplete":true}`,
	}
	for rel, content := range files {
		path := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

// agyEnvYAML is the env block (at indent) pointing agy at home and fake.
func agyEnvYAML(indent, home string, fake *fakeGemini) string {
	return fmt.Sprintf("%senv:\n%s  HOME: %s\n%s  GEMINI_API_KEY: fake\n%s  GOOGLE_GEMINI_BASE_URL: %s\n",
		indent, indent, home, indent, indent, fake.srv.URL)
}

func assertLeoPluginInstalled(t *testing.T, home string) {
	t.Helper()
	hooks, err := os.ReadFile(filepath.Join(home, ".gemini", "config", "plugins", "leo", "hooks.json"))
	if err != nil {
		t.Fatalf("leo agy plugin not installed under the agy HOME: %v", err)
	}
	if !strings.Contains(string(hooks), leoBin) {
		t.Fatalf("plugin hooks do not call this leo (%s):\n%s", leoBin, hooks)
	}
}

func TestAntigravityOneshotTask(t *testing.T) {
	requireAgy(t)
	fake := startFakeGemini(t)
	home := agyHome(t)
	ws := mkTempE2EDir(t, "leo-e2e-agy-task-*")
	cfg := fmt.Sprintf("defaults:\n  harness: antigravity\n  model: %s\ntasks:\n  agytask:\n    workspace: %s\n    schedule: \"0 9 * * *\"\n    prompt_file: prompts/T.md\n    enabled: true\n%s",
		agyE2EModel, ws, agyEnvYAML("    ", home, fake))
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

	stdout, stderr, code := runLeo(t, ws, nil, "run", "agytask", "-c", cfgPath)
	if code != 0 {
		t.Fatalf("leo run exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	if !fake.sawAll("MARK-task1") {
		t.Fatal("agy never sent the task prompt to the model")
	}
	if !fake.sawAll("MARK-task1", "leo_skill") {
		t.Fatal("leo's system context (SessionStart hook) never reached the model")
	}
	assertLeoPluginInstalled(t, home)
}

func TestAntigravityAgentDiscoversItsConversation(t *testing.T) {
	requireAgy(t)
	fake := startFakeGemini(t)
	home := agyHome(t)
	s := newInteractiveE2EWithOptions(t, interactiveOptions{
		extraConfig: func(ws string) string {
			return fmt.Sprintf("  agyagent:\n    harness: antigravity\n    model: %s\n    workspace: %s\n%s", agyE2EModel, ws, agyEnvYAML("    ", home, fake))
		},
	})
	var out map[string]any
	s.request(t, http.MethodPost, "/api/agent/spawn", map[string]string{"template": "agyagent", "name": "agy-e2e", "prompt": "hello MARK-agent1"}, &out)

	deadline := time.Now().Add(90 * time.Second)
	for !fake.sawAll("MARK-agent1") {
		if time.Now().After(deadline) {
			t.Fatalf("the opening prompt never reached the model\nservice output:\n%s", s.output.String())
		}
		time.Sleep(200 * time.Millisecond)
	}
	id := pollAgentstoreSessionID(t, s.ws, "agy-e2e", 60*time.Second)
	if !regexp.MustCompile(`^[0-9a-f-]{36}$`).MatchString(id) {
		t.Fatalf("stored session id %q is not an agy conversation id", id)
	}
	assertLeoPluginInstalled(t, home)
}

func TestAntigravityInteractiveDispatchReopens(t *testing.T) {
	requireAgy(t)
	fake := startFakeGemini(t)
	home := agyHome(t)
	var repo string
	s := newInteractiveE2EWithOptions(t, interactiveOptions{
		extraConfig: func(ws string) string {
			repo = filepath.Join(ws, "repo")
			return fmt.Sprintf("  agydispatch:\n    harness: antigravity\n    model: %s\n    workspace: %s\n%s", agyE2EModel, repo, agyEnvYAML("    ", home, fake))
		},
		beforeStart: func(string) { initE2ERepo(t, repo) },
	})
	var started consult.Started
	s.request(t, http.MethodPost, "/api/dispatch", map[string]any{"template": "agydispatch", "prompt": "first MARK-d1", "cwd": repo, "mode": "interactive", "isolation": "worktree"}, &started)
	first := s.waitTurn(t, started.ID+"#1", 90*time.Second)
	if first.Outcome != consult.TurnFinished || first.Text != "AGY-REPLY MARK-d1" {
		t.Fatalf("opening turn = %+v", first)
	}
	parked := s.waitForParked(t, started.ID)
	if parked.SessionID == "" {
		t.Fatal("the parked dispatch has no conversation id")
	}

	sent := s.send(t, started.ID, "second MARK-d2")
	second := s.waitTurn(t, sent.TurnID, 90*time.Second)
	if second.Outcome != consult.TurnFinished || second.Text != "AGY-REPLY MARK-d2" {
		t.Fatalf("reopened turn = %+v", second)
	}
	if !fake.sawAll("MARK-d1", "MARK-d2") {
		t.Fatal("the reopened turn did not continue the first conversation")
	}
	if again := s.waitForParked(t, started.ID); again.SessionID != parked.SessionID {
		t.Fatalf("conversation after reopen = %q, want %q", again.SessionID, parked.SessionID)
	}
}

// waitTurn waits for one dispatch turn, longer than wait's single poll: a
// real agy needs seconds to boot.
func (s *interactiveE2E) waitTurn(t *testing.T, id string, timeout time.Duration) consult.Entry {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		var out []consult.Entry
		s.request(t, http.MethodGet, "/api/dispatch/wait?id="+id+"&timeout=5", nil, &out)
		if len(out) == 1 && out[0].Status != consult.StatusRunning && out[0].Outcome != "" {
			return out[0]
		}
		if time.Now().After(deadline) {
			t.Fatalf("turn %s did not finish: %+v\nservice output:\n%s", id, out, s.output.String())
		}
	}
}
