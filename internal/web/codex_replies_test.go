package web

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/blackpaw-studio/leo/internal/chat"
	"github.com/blackpaw-studio/leo/internal/codexapp"
	"github.com/blackpaw-studio/leo/internal/harness"
	"github.com/blackpaw-studio/leo/internal/observe"
)

func codexUserItem(t *testing.T, id, text string) codexapp.Item {
	t.Helper()
	content, err := json.Marshal([]map[string]string{{"type": "text", "text": text}})
	if err != nil {
		t.Fatal(err)
	}
	return codexapp.Item{Type: codexapp.ItemUserMessage, ClientID: id, Content: content}
}

func codexSays(text string) codexapp.Item {
	return codexapp.Item{Type: codexapp.ItemAgentMessage, Text: text}
}

// codexChat is a chat server whose agent "assistant" is a codex agent behind
// an app-server, wired as StartChat leaves it.
func codexChat(t *testing.T) (chatServer, *fakeCodexRouter) {
	t.Helper()
	cs := newChatServer(t)
	router := &fakeCodexRouter{agent: "assistant", attached: true, owned: "t-new"}
	cs.s.codex = router
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cs.s.StartChat(ctx)
	if router.onTurns == nil {
		t.Fatal("nothing listens to codex turns")
	}
	return cs, router
}

// ask stores a chat message delivered to the assistant whose reply is still to
// be captured, and returns the id it was sent under.
func (cs chatServer) ask(t *testing.T, text string) string {
	t.Helper()
	w := chatRequest(t, cs.s, http.MethodPost, "/api/v1/chat/assistant/messages", testAPIToken, `{"text":"`+text+`"}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("send = %d %s", w.Code, w.Body)
	}
	var m chat.Message
	decodeChatData(t, w, &m)
	for m.State != chat.StateDelivered {
		<-cs.events
		var err error
		if m, err = cs.store.Message(m.ID); err != nil {
			t.Fatal(err)
		}
	}
	captures, err := cs.store.Captures("assistant")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(captures, func(c chat.Capture) bool { return c.MessageID == m.ID }) {
		t.Fatalf("no capture for %s: %+v", m.ID, captures)
	}
	return "chat-" + m.ID
}

func (cs chatServer) said(t *testing.T) []string {
	t.Helper()
	page, _, err := cs.store.Messages("assistant", chat.Page{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range page {
		if m.Direction == chat.DirectionOut {
			out = append(out, m.Text)
		}
	}
	slices.Reverse(out)
	return out
}

func TestCodexTurnsBecomeOneReply(t *testing.T) {
	cs, router := codexChat(t)
	ref := cs.ask(t, "hello")
	done := codexapp.ThreadTurns{Thread: "t-1", Turns: []codexapp.Turn{{
		Status: codexapp.TurnCompleted,
		Items: []codexapp.Item{
			codexUserItem(t, ref, "hello"),
			codexSays("Looking."),
			{Type: codexapp.ItemAgentMessage, Phase: codexapp.PhaseFinalAnswer, Text: "hi there"},
		},
	}}}
	router.onTurns("assistant", done)
	router.onTurns("assistant", done) // the same turns are read again and again
	if got := cs.said(t); !slices.Equal(got, []string{"hi there"}) {
		t.Errorf("replies = %q", got)
	}
}

func TestCodexTurnWithAChatPostIsNotCapturedAgain(t *testing.T) {
	cs, router := codexChat(t)
	ref := cs.ask(t, "hello")
	router.onTurns("assistant", codexapp.ThreadTurns{Turns: []codexapp.Turn{{
		Status: codexapp.TurnCompleted,
		Items: []codexapp.Item{
			codexUserItem(t, ref, "hello"),
			{Type: codexapp.ItemMCPToolCall, Server: "leo", Tool: "leo_chat_post"},
			codexSays("posted it"),
		},
	}}})
	if got := cs.said(t); len(got) != 0 {
		t.Errorf("replies = %q, want none", got)
	}
}

// As for claude: a turn cut short says what it had said once a later turn
// completes, and nothing before.
func TestCodexInterruptedTurnRepliesOnceALaterOneCompletes(t *testing.T) {
	for _, cut := range []codexapp.TurnStatus{codexapp.TurnInterrupted, codexapp.TurnFailed} {
		t.Run(string(cut), func(t *testing.T) {
			cs, router := codexChat(t)
			ref := cs.ask(t, "hello")
			first := codexapp.Turn{Status: cut, Items: []codexapp.Item{codexUserItem(t, ref, "hello"), codexSays("Half an answer.")}}
			router.onTurns("assistant", codexapp.ThreadTurns{Turns: []codexapp.Turn{first}})
			if got := cs.said(t); len(got) != 0 {
				t.Fatalf("replied %q before anything completed", got)
			}
			next := codexapp.Turn{Status: codexapp.TurnInProgress, Items: []codexapp.Item{codexUserItem(t, "", "typed"), codexSays("Other.")}}
			router.onTurns("assistant", codexapp.ThreadTurns{Turns: []codexapp.Turn{first, next}})
			if got := cs.said(t); len(got) != 0 {
				t.Fatalf("replied %q while the next turn runs", got)
			}
			next.Status = codexapp.TurnCompleted
			router.onTurns("assistant", codexapp.ThreadTurns{Turns: []codexapp.Turn{first, next}})
			if got := cs.said(t); !slices.Equal(got, []string{"Half an answer."}) {
				t.Errorf("replies = %q", got)
			}
		})
	}
}

// Codex can leave a turn it was killed in marked as running. It ends where the
// next one starts, so a later answer is not taken for its reply.
func TestCodexTurnLeftRunningEndsWhereTheNextStarts(t *testing.T) {
	cs, router := codexChat(t)
	ref := cs.ask(t, "hello")
	router.onTurns("assistant", codexapp.ThreadTurns{Turns: []codexapp.Turn{
		{Status: codexapp.TurnInProgress, Items: []codexapp.Item{codexUserItem(t, ref, "hello"), codexSays("Half.")}},
		{Status: codexapp.TurnCompleted, Items: []codexapp.Item{codexUserItem(t, "", "typed"), codexSays("Other.")}},
	}})
	if got := cs.said(t); !slices.Equal(got, []string{"Half."}) {
		t.Errorf("replies = %q", got)
	}
}

// An attached agent's turns are read from its app-server. Taking the reply from
// the hook as well could answer with another turn's text.
func TestCodexStopHookSkipsCaptureOnlyWhileAttached(t *testing.T) {
	for _, attached := range []bool{true, false} {
		cs, router := codexChat(t)
		router.attached = attached
		cs.svc.handles = map[string]resolvedHandle{"assistant": {harnessName: "codex", handle: harness.SessionHandle{Name: "assistant", IDs: staticIDs("t-old")}}}
		cs.s.attention = observe.NewAttentionStore(nil)
		cs.s.attention.RegisterToken("tok", "assistant")
		cs.ask(t, "hello")
		transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
		if err := os.WriteFile(transcript, []byte(`{"type":"user","message":{"content":"[Leo Chat] hello"}}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		body := `{"token":"tok","payload":{"hook_event_name":"Stop","session_id":"t-old","last_assistant_message":"from the hook","transcript_path":"` + transcript + `"}}`
		if w := chatRequest(t, cs.s, http.MethodPost, "/api/agent/hook", testAgentToken, body); w.Code != http.StatusOK {
			t.Fatalf("hook = %d %s", w.Code, w.Body)
		}
		want := []string{"from the hook"}
		if attached {
			want = nil
		}
		if got := cs.said(t); !slices.Equal(got, want) {
			t.Errorf("attached=%v: replies = %q, want %q", attached, got, want)
		}
		if att, _ := cs.s.attention.Get("assistant"); att.State != observe.AttentionFinished {
			t.Errorf("attached=%v: attention = %q after Stop", attached, att.State)
		}
	}
}

// After /new the thread's id is stored only once it has a turn, but its hooks
// come from the first prompt on.
func TestCodexHooksFromTheAppServersThreadsAreTheAgents(t *testing.T) {
	for _, tc := range []struct {
		name, session string
		routed        bool
		want          bool
	}{
		{"stored thread", "t-old", true, true},
		{"new thread", "t-new", true, true},
		{"foreign session", "t-foreign", true, false},
		{"new thread without app-server", "t-new", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newHookServer(t)
			s.agentSvc.(*mockAgentService).handles["leo-b"] = resolvedHandle{harnessName: "codex", handle: harness.SessionHandle{Name: "leo-b", IDs: staticIDs("t-old")}}
			if tc.routed {
				s.codex = &fakeCodexRouter{agent: "leo-b", attached: true, owned: "t-new"}
			}
			postHook(t, s, "tok-b", `{"hook_event_name":"Stop","session_id":"`+tc.session+`"}`)
			if _, got := s.attention.Get("leo-b"); got != tc.want {
				t.Errorf("taken as the agent's = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCodexWarningIsNotedInTheAgentsThread(t *testing.T) {
	cs, router := codexChat(t)
	if router.onWarn == nil {
		t.Fatal("nothing listens to codex warnings")
	}
	router.onWarn("assistant", "the sandbox is off")
	page, _, err := cs.store.Messages("assistant", chat.Page{Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 1 || page[0].Kind != chat.KindSystem || page[0].Text != "the sandbox is off" {
		t.Errorf("thread = %+v", page)
	}
}
