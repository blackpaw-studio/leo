package chat

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCanonicalToolInput(t *testing.T) {
	canon := func(tool, in string) string {
		t.Helper()
		got, err := CanonicalToolInput(tool, json.RawMessage(in))
		if err != nil {
			t.Fatalf("CanonicalToolInput(%s, %s): %v", tool, in, err)
		}
		return got
	}

	same := []struct{ name, a, b string }{
		{"key order", `{"command":"ls","timeout":5}`, `{"timeout":5,"command":"ls"}`},
		{"whitespace between tokens", `{"command":"ls"}`, "{ \"command\" :\n \"ls\" }"},
		{"number format", `{"timeout":5}`, `{"timeout":5.0}`},
		{"unescaped html", `{"command":"a<b&c"}`, `{"command":"a\u003cb\u0026c"}`},
	}
	for _, c := range same {
		if a, b := canon("Bash", c.a), canon("Bash", c.b); a != b {
			t.Errorf("%s: %q != %q", c.name, a, b)
		}
	}

	differ := []struct{ name, toolA, a, toolB, b string }{
		{"extra space in command", "Bash", `{"command":"git push"}`, "Bash", `{"command":"git  push"}`},
		{"different args", "Bash", `{"command":"git push origin main"}`, "Bash", `{"command":"git push origin dev"}`},
		{"sandbox flag is part of the key", "Bash", `{"command":"ls"}`, "Bash", `{"command":"ls","dangerouslyDisableSandbox":true}`},
		{"background flag is part of the key", "Bash", `{"command":"ls"}`, "Bash", `{"command":"ls","run_in_background":true}`},
		{"timeout is part of the key", "Bash", `{"command":"ls"}`, "Bash", `{"command":"ls","timeout":9}`},
		{"description is kept for other tools", "Write", `{"file_path":"/a","description":"x"}`, "Write", `{"file_path":"/a","description":"y"}`},
	}
	for _, c := range differ {
		if a, b := canon(c.toolA, c.a), canon(c.toolB, c.b); a == b {
			t.Errorf("%s: both canonicalise to %q", c.name, a)
		}
	}

	if a, b := canon("Bash", `{"command":"ls","description":"list"}`), canon("Bash", `{"command":"ls"}`); a != b {
		t.Errorf("Bash description must not be part of the key: %q != %q", a, b)
	}
	if got := canon("Bash", `{"timeout":5,"command":"ls"}`); got != `{"command":"ls","timeout":5}` {
		t.Errorf("canonical form = %s", got)
	}
}

func TestCanonicalToolInput_RejectsNonObjects(t *testing.T) {
	for _, in := range []string{``, `null`, `[1]`, `"x"`, `{`} {
		if got, err := CanonicalToolInput("Bash", json.RawMessage(in)); err == nil {
			t.Errorf("CanonicalToolInput(%q) = %q, want error", in, got)
		}
	}
}

func deniedEvent(tool, input, reason string) HookEvent {
	return HookEvent{Event: "PermissionDenied", ToolName: tool, ToolInput: json.RawMessage(input), Reason: reason}
}

func openDeniedCards(t *testing.T, f *harnessFixture, agent string) []Message {
	t.Helper()
	open, err := f.store.OpenMessages(agent, KindPermission, StateOpen)
	if err != nil {
		t.Fatal(err)
	}
	return open
}

func TestOfferDeniedAction_PostsOnceWhileOpen(t *testing.T) {
	f := newFixture(t)
	ev := deniedEvent("Bash", `{"command":"git push origin main","description":"push"}`, "Destructive or Unwanted Actions")

	f.svc.OnHook("assistant", ev)
	f.svc.OnHook("assistant", deniedEvent("Bash", `{"description":"again","command":"git push origin main"}`, "Destructive"))

	cards := openDeniedCards(t, f, "assistant")
	if len(cards) != 1 {
		t.Fatalf("got %d open cards, want 1 (dedupe)", len(cards))
	}
	c := cards[0]
	if c.Kind != KindPermission || c.Direction != DirectionOut || c.Input == nil || c.Input.Type != InputButtons {
		t.Fatalf("card shape = %+v", c)
	}
	if c.Permission == nil || !c.Permission.Denied || c.Permission.Tool != "Bash" || c.Permission.Reason != "Destructive or Unwanted Actions" {
		t.Fatalf("permission = %+v", c.Permission)
	}
	const wantInput = `{"command":"git push origin main"}`
	if c.Permission.Summary != wantInput || string(c.Permission.input) != wantInput {
		t.Fatalf("summary/input = %q / %q, want %s", c.Permission.Summary, c.Permission.input, wantInput)
	}
	for _, part := range []string{"Bash", wantInput, "Destructive or Unwanted Actions"} {
		if !strings.Contains(c.Text, part) {
			t.Errorf("card text %q lacks %q", c.Text, part)
		}
	}

	// Another agent, or other input, is a different action: its own card.
	f.svc.OnHook("web", ev)
	f.svc.OnHook("assistant", deniedEvent("Bash", `{"command":"git push origin dev"}`, "x"))
	if got := len(openDeniedCards(t, f, "assistant")); got != 2 {
		t.Fatalf("assistant has %d open cards, want 2", got)
	}
	if got := len(openDeniedCards(t, f, "web")); got != 1 {
		t.Fatalf("web has %d open cards, want 1", got)
	}
}

func TestOfferDeniedAction_ShowsTheFullInput(t *testing.T) {
	f := newFixture(t)
	long := strings.Repeat("x", 2*maxPermissionSummaryRunes)
	f.svc.OnHook("assistant", deniedEvent("Bash", `{"command":"echo `+long+`"}`, "r"))
	cards := openDeniedCards(t, f, "assistant")
	if len(cards) != 1 || !strings.Contains(cards[0].Text, long) || !strings.Contains(cards[0].Permission.Summary, long) {
		t.Fatal("the card must carry the whole input, unclipped")
	}
}

func TestOfferDeniedAction_RefusesWhatItCannotShowInFull(t *testing.T) {
	f := newFixture(t)
	huge := strings.Repeat("x", MaxTextBytes)
	f.svc.OnHook("assistant", deniedEvent("Bash", `{"command":"`+huge+`"}`, "r"))
	f.svc.OnHook("assistant", deniedEvent("Bash", `not json`, "r"))
	f.svc.OnHook("assistant", deniedEvent("", `{"command":"ls"}`, "r"))
	if got := len(openDeniedCards(t, f, "assistant")); got != 0 {
		t.Fatalf("%d cards for inputs that cannot be shown whole", got)
	}
}

func TestOfferDeniedAction_ConfigOffPostsNothing(t *testing.T) {
	f := newFixture(t)
	off := false
	f.cfg.Chat.ApproveDeniedActions = &off
	f.svc.OnHook("assistant", deniedEvent("Bash", `{"command":"ls"}`, "r"))
	if got := len(openDeniedCards(t, f, "assistant")); got != 0 {
		t.Fatalf("%d cards with approve_denied_actions off", got)
	}
}

func TestOfferDeniedAction_UnansweredCardExpiresAfterTheGrantWindow(t *testing.T) {
	f := newFixture(t)
	f.svc.OnHook("assistant", deniedEvent("Bash", `{"command":"ls"}`, "r"))
	if d := <-f.timers.got; d != DeniedActionTTL {
		t.Fatalf("expiry timer = %s, want %s", d, DeniedActionTTL)
	}
	f.timers.fireLast()
	f.pub.waitUpdate(t)
	if got := len(openDeniedCards(t, f, "assistant")); got != 0 {
		t.Fatalf("the unanswered card is still open")
	}
	// With the card closed, the same denial is offered afresh.
	f.svc.OnHook("assistant", deniedEvent("Bash", `{"command":"ls"}`, "r"))
	if got := len(openDeniedCards(t, f, "assistant")); got != 1 {
		t.Fatalf("%d cards after re-denial, want 1", got)
	}
}
