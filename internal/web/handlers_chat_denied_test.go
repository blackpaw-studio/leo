package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/chat"
	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/harness"
	"github.com/blackpaw-studio/leo/internal/observe"
)

const deniedPushHook = `{"token":"tok-a","payload":{"hook_event_name":"PermissionDenied","tool_name":"Bash","tool_input":{"command":"git push origin main"},"reason":"Destructive"}}`

// newDeniedServer is a chat server with a claude agent "assistant" reachable
// by launch token tok-a.
func newDeniedServer(t *testing.T) chatServer {
	t.Helper()
	cs := newChatServer(t)
	cs.svc.handles = map[string]resolvedHandle{"assistant": {harnessName: "claude"}}
	cs.s.attention = observe.NewAttentionStore(nil)
	cs.s.attention.RegisterToken("tok-a", "assistant")
	return cs
}

func preapprove(t *testing.T, cs chatServer, body string) *httptest.ResponseRecorder {
	t.Helper()
	return chatRequest(t, cs.s, http.MethodPost, "/api/agent/preapprove", testAgentToken, body)
}

func preapproveBody(token, command string) string {
	return `{"token":"` + token + `","payload":{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"` + command + `"}}}`
}

func setApproveDenied(t *testing.T, cs chatServer, on bool) {
	t.Helper()
	if _, msg := cs.s.mutateConfig(func(c *config.Config) error {
		c.Chat.ApproveDeniedActions = &on
		return nil
	}); msg != "" {
		t.Fatal(msg)
	}
}

func isAllow(w *httptest.ResponseRecorder) bool {
	return w.Code == http.StatusOK && strings.Contains(w.Body.String(), `"allow":true`)
}

func TestAgentPreapprove_AllowsGrantedOnce(t *testing.T) {
	cs := newDeniedServer(t)
	if w := chatRequest(t, cs.s, http.MethodPost, "/api/agent/hook", testAgentToken, deniedPushHook); w.Code != http.StatusOK {
		t.Fatalf("hook = %d %s", w.Code, w.Body)
	}
	card := waitEvent(t, cs.events, chat.KindPermission)
	if card.Permission == nil || !card.Permission.Denied || card.Permission.Summary != `{"command":"git push origin main"}` {
		t.Fatalf("card = %+v", card.Permission)
	}

	if isAllow(preapprove(t, cs, preapproveBody("tok-a", "git push origin main"))) {
		t.Fatal("allowed before anyone approved")
	}
	if w := chatRequest(t, cs.s, http.MethodPost, "/api/v1/chat/assistant/messages/"+card.ID+"/answer", testAPIToken, `{"values":["allow"]}`); w.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", w.Code, w.Body)
	}
	if isAllow(preapprove(t, cs, preapproveBody("tok-a", "git push origin dev"))) {
		t.Fatal("a different command was allowed")
	}
	if !isAllow(preapprove(t, cs, preapproveBody("tok-a", "git push origin main"))) {
		t.Fatal("the approved command was not allowed")
	}
	if isAllow(preapprove(t, cs, preapproveBody("tok-a", "git push origin main"))) {
		t.Fatal("the grant allowed the command twice")
	}
}

func TestAgentPreapprove_UnknownTokenOrForeignSession(t *testing.T) {
	cs := newDeniedServer(t)
	cs.s.chat.OnHook("assistant", chat.HookEvent{Event: "PermissionDenied", ToolName: "Bash", ToolInput: []byte(`{"command":"git push origin main"}`)})
	card := waitEvent(t, cs.events, chat.KindPermission)
	if w := chatRequest(t, cs.s, http.MethodPost, "/api/v1/chat/assistant/messages/"+card.ID+"/answer", testAPIToken, `{"values":["allow"]}`); w.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", w.Code, w.Body)
	}

	for name, body := range map[string]string{
		"unknown token":   preapproveBody("nope", "git push origin main"),
		"empty token":     preapproveBody("", "git push origin main"),
		"bad payload":     `{"token":"tok-a","payload":"x"}`,
		"no payload":      `{"token":"tok-a"}`,
		"not json":        `nope`,
		"empty tool":      `{"token":"tok-a","payload":{"tool_input":{"command":"git push origin main"}}}`,
		"foreign session": `{"token":"tok-a","payload":{"session_id":"someone-else","tool_name":"Bash","tool_input":{"command":"git push origin main"}}}`,
	} {
		if name == "foreign session" {
			cs.svc.handles = map[string]resolvedHandle{"assistant": {harnessName: "claude", handle: harness.SessionHandle{Name: "assistant", IDs: staticIDs("the-agents-own")}}}
		}
		w := preapprove(t, cs, body)
		if isAllow(w) {
			t.Errorf("%s: allowed", name)
		}
	}
	// None of the refusals spent the grant.
	cs.svc.handles = map[string]resolvedHandle{"assistant": {harnessName: "claude"}}
	if !isAllow(preapprove(t, cs, preapproveBody("tok-a", "git push origin main"))) {
		t.Fatal("a refused request consumed the grant")
	}
}

func TestAgentPreapprove_ConfigOff(t *testing.T) {
	cs := newDeniedServer(t)
	cs.s.chat.OnHook("assistant", chat.HookEvent{Event: "PermissionDenied", ToolName: "Bash", ToolInput: []byte(`{"command":"ls"}`)})
	card := waitEvent(t, cs.events, chat.KindPermission)
	if w := chatRequest(t, cs.s, http.MethodPost, "/api/v1/chat/assistant/messages/"+card.ID+"/answer", testAPIToken, `{"values":["allow"]}`); w.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", w.Code, w.Body)
	}
	setApproveDenied(t, cs, false)
	if isAllow(preapprove(t, cs, preapproveBody("tok-a", "ls"))) {
		t.Fatal("a grant was honoured with approve_denied_actions off")
	}
}

func TestAgentHook_DeniedNoCardWhenOff(t *testing.T) {
	cs := newDeniedServer(t)
	setApproveDenied(t, cs, false)
	if w := chatRequest(t, cs.s, http.MethodPost, "/api/agent/hook", testAgentToken, deniedPushHook); w.Code != http.StatusOK {
		t.Fatalf("hook = %d %s", w.Code, w.Body)
	}
	cs.s.chat.Flush()
	select {
	case ev := <-cs.events:
		if p, ok := ev.Payload.(*chat.MessagePayload); ok {
			t.Fatalf("a denial posted %s with the feature off", p.Message.Kind)
		}
	default:
	}
}

func TestChatAnswer_DeniedCardRefusesTheSocket(t *testing.T) {
	cs := newDeniedServer(t)
	cs.s.chat.OnHook("assistant", chat.HookEvent{Event: "PermissionDenied", ToolName: "Bash", ToolInput: []byte(`{"command":"ls"}`)})
	card := waitEvent(t, cs.events, chat.KindPermission)

	w := httptest.NewRecorder()
	cs.s.ChatHandler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/chat/assistant/messages/"+card.ID+"/answer", strings.NewReader(`{"values":["allow"]}`)))
	if w.Code != http.StatusForbidden {
		t.Fatalf("socket approve = %d %s, want 403", w.Code, w.Body)
	}
	if isAllow(preapprove(t, cs, preapproveBody("tok-a", "ls"))) {
		t.Fatal("a refused socket answer made a grant")
	}
	// An agent's own token is no operator.
	if w := chatRequest(t, cs.s, http.MethodPost, "/api/v1/chat/assistant/messages/"+card.ID+"/answer", testAgentToken, `{"values":["allow"]}`); w.Code != http.StatusForbidden {
		t.Fatalf("agent-token approve = %d, want 403", w.Code)
	}
}
