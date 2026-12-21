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
	cs.s.endChatLaunchesWithTheirTokens() // what New does once WithAttention has run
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
	denyAs(t, cs, "tok-a", `{"command":"git push origin main"}`)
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
	denyAs(t, cs, "tok-a", `{"command":"ls"}`)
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
	denyAs(t, cs, "tok-a", `{"command":"ls"}`)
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

// denyAs reports a classifier denial of a Bash call through the hook route,
// as the agent holding token would.
func denyAs(t *testing.T, cs chatServer, token, input string) {
	t.Helper()
	body := `{"token":"` + token + `","payload":{"hook_event_name":"PermissionDenied","tool_name":"Bash","tool_input":` + input + `,"reason":"r"}}`
	chatRequest(t, cs.s, http.MethodPost, "/api/agent/hook", testAgentToken, body)
}

func approveCard(t *testing.T, cs chatServer, card chat.Message) {
	t.Helper()
	if w := chatRequest(t, cs.s, http.MethodPost, "/api/v1/chat/assistant/messages/"+card.ID+"/answer", testAPIToken, `{"values":["allow"]}`); w.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", w.Code, w.Body)
	}
}

// P1-1: rename the victim away, rename the attacker onto the victim's old
// name; the attacker's launch must not inherit the victim's grant.
func TestAgentPreapprove_RenameSwapCannotStealAGrant(t *testing.T) {
	cs := newDeniedServer(t)
	cs.svc.handles["mallory"] = resolvedHandle{harnessName: "claude"}
	cs.s.attention.RegisterToken("tok-mallory", "mallory")
	denyAs(t, cs, "tok-a", `{"command":"git push origin main"}`)
	approveCard(t, cs, waitEvent(t, cs.events, chat.KindPermission))

	cs.s.attention.Move("assistant", "victim")
	cs.s.attention.Move("mallory", "assistant")
	cs.svc.handles["assistant"] = resolvedHandle{harnessName: "claude"}
	cs.svc.handles["victim"] = resolvedHandle{harnessName: "claude"}

	if isAllow(preapprove(t, cs, preapproveBody("tok-mallory", "git push origin main"))) {
		t.Fatal("the attacker, now named like the victim, consumed the victim's grant")
	}
	if !isAllow(preapprove(t, cs, preapproveBody("tok-a", "git push origin main"))) {
		t.Fatal("the victim's own launch lost its grant to a refused request")
	}
}

// A relaunch is a new launch: the old launch's grant is not inherited, and
// its card is closed once the old token is retired.
func TestAgentPreapprove_RelaunchDoesNotInheritAGrant(t *testing.T) {
	cs := newDeniedServer(t)
	denyAs(t, cs, "tok-a", `{"command":"git push origin main"}`)
	card := waitEvent(t, cs.events, chat.KindPermission)
	approveCard(t, cs, card)

	cs.s.attention.UnregisterToken("tok-a")
	cs.s.attention.RegisterToken("tok-a2", "assistant")

	if isAllow(preapprove(t, cs, preapproveBody("tok-a2", "git push origin main"))) {
		t.Fatal("a relaunched agent inherited the old launch's grant")
	}
	if isAllow(preapprove(t, cs, preapproveBody("tok-a", "git push origin main"))) {
		t.Fatal("a retired token was honoured")
	}
	got, err := cs.store.Message(card.ID)
	if err != nil || got.ClosedReason != chat.ClosedExpired {
		t.Fatalf("old launch's card = %+v (err %v), want closed expired when its token retired", got, err)
	}
}

func TestAgentPreapprove_OversizeInputRefused(t *testing.T) {
	cs := newDeniedServer(t)
	denyAs(t, cs, "tok-a", `{"command":"ls"}`)
	approveCard(t, cs, waitEvent(t, cs.events, chat.KindPermission))
	big := strings.Repeat("x", chat.MaxToolInputBytes)
	if isAllow(preapprove(t, cs, `{"token":"tok-a","payload":{"tool_name":"Bash","tool_input":{"command":"`+big+`"}}}`)) {
		t.Fatal("an oversize input was allowed")
	}
	if !isAllow(preapprove(t, cs, preapproveBody("tok-a", "ls"))) {
		t.Fatal("the refused oversize call spent the grant")
	}
}
