package chat

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// transcript builds a Claude JSONL transcript.
type transcript []string

func (tr transcript) user(text string) transcript {
	return append(tr, line(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": text}}))
}

// userAt is a prompt carrying Claude's entry timestamp.
func (tr transcript) userAt(text string, at time.Time) transcript {
	return append(tr, line(map[string]any{"type": "user", "timestamp": at.Format(time.RFC3339Nano), "message": map[string]any{"role": "user", "content": text}}))
}

func (tr transcript) userBlocks(text string) transcript {
	return append(tr, line(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": text}}}}))
}

func (tr transcript) meta(text string) transcript {
	return append(tr, line(map[string]any{"type": "user", "isMeta": true, "message": map[string]any{"role": "user", "content": text}}))
}

func (tr transcript) toolResult() transcript {
	return append(tr, line(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "content": "ok"}}}}))
}

func (tr transcript) assistant(text string) transcript {
	return append(tr, line(map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": text}}}}))
}

func (tr transcript) toolUse() transcript {
	return append(tr, line(map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "name": "Bash"}}}}))
}

// chatPost is an assistant entry calling leo_chat_post, as Claude names an
// MCP tool.
func (tr transcript) chatPost() transcript {
	return append(tr, line(map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "name": "mcp__leo__leo_chat_post", "input": map[string]any{"text": "posted"}}}}}))
}

func (tr transcript) write(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(p, []byte(strings.Join(tr, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func line(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

var captureNow = time.Date(2026, 10, 12, 18, 0, 0, 0, time.UTC)

func capture(id, prompt string) Capture {
	return Capture{MessageID: id, Agent: "assistant", Prompt: prompt, DeliveredAt: captureNow.Add(-time.Minute)}
}

func resolveOne(t *testing.T, tr transcript, c Capture, last string) CaptureOutcome {
	t.Helper()
	out, _ := ResolveCaptures(ReadTranscript(tr.write(t)), []Capture{c}, last, captureNow, time.Time{})
	if len(out) != 1 {
		t.Fatalf("outcomes = %+v", out)
	}
	return out[0]
}

func TestCapturePostsFinalAssistantMessageOfTheChatTurn(t *testing.T) {
	p := "[Leo Chat] what's the weather"
	tr := transcript{}.user("earlier").assistant("earlier reply").
		user(p).assistant("Let me check.").toolUse().toolResult().assistant("Sunny, 21°C.")
	got := resolveOne(t, tr, capture("m1", p), "")
	if got.Action != CapturePost || got.Text != "Sunny, 21°C." {
		t.Fatalf("outcome = %+v", got)
	}
}

func TestCapturePrefersStopPayloadForTheCurrentTurn(t *testing.T) {
	p := "[Leo Chat] hi"
	tr := transcript{}.user(p).assistant("partial")
	got := resolveOne(t, tr, capture("m1", p), "Hello there!")
	if got.Action != CapturePost || got.Text != "Hello there!" {
		t.Fatalf("outcome = %+v", got)
	}
}

func TestCaptureMatchesWhitespaceNormalisedAndBlockContent(t *testing.T) {
	p := "[Leo Chat] line one\nline two"
	tr := transcript{}.userBlocks("[Leo Chat]  line one line two").assistant("ok")
	if got := resolveOne(t, tr, capture("m1", p), ""); got.Action != CapturePost {
		t.Fatalf("outcome = %+v", got)
	}
}

// A non-chat prompt supersedes the capture (its own Stop was missed): the
// text the agent wrote before it is the reply, not the later turn's.
func TestCaptureSupersededPostsTheTextBeforeTheNewPrompt(t *testing.T) {
	p := "[Leo Chat] summarise"
	tr := transcript{}.user(p).assistant("Summary: all green.").toolUse().toolResult().
		user("[message from web] deploy done").assistant("noted")
	if got := resolveOne(t, tr, capture("m1", p), "noted"); got.Action != CapturePost || got.Text != "Summary: all green." {
		t.Fatalf("outcome = %+v", got)
	}
}

func TestCaptureSupersededWithNothingSaidPostsNothing(t *testing.T) {
	p := "[Leo Chat] summarise"
	tr := transcript{}.user(p).toolUse().toolResult().user("[message from web] deploy done").assistant("noted")
	if got := resolveOne(t, tr, capture("m1", p), "noted"); got.Action != CaptureDrop {
		t.Fatalf("outcome = %+v", got)
	}
}

func TestCaptureSupersededAfterAToolPostPostsNothing(t *testing.T) {
	p := "[Leo Chat] summarise"
	tr := transcript{}.user(p).chatPost().toolResult().assistant("Posted it.").
		user("[message from web] deploy done").assistant("noted")
	if got := resolveOne(t, tr, capture("m1", p), "noted"); got.Action != CaptureDrop {
		t.Fatalf("outcome = %+v", got)
	}
}

func TestCaptureTaskNotificationMidTurnDoesNotSupersede(t *testing.T) {
	p := "[Leo Chat] run the build"
	tr := transcript{}.user(p).toolUse().toolResult().
		user("<task-notification>\n<task-id>b1</task-id>\n</task-notification>").assistant("Build passed.")
	got := resolveOne(t, tr, capture("m1", p), "Build passed.")
	if got.Action != CapturePost || got.Text != "Build passed." {
		t.Fatalf("outcome = %+v", got)
	}
}

func TestCaptureIgnoresMetaEntries(t *testing.T) {
	p := "[Leo Chat] hi"
	tr := transcript{}.user(p).meta("<local-command-caveat>x</local-command-caveat>").assistant("hello")
	if got := resolveOne(t, tr, capture("m1", p), ""); got.Action != CapturePost || got.Text != "hello" {
		t.Fatalf("outcome = %+v", got)
	}
}

func TestCaptureNotYetSubmittedIsKeptThenExpires(t *testing.T) {
	tr := transcript{}.user("something else").assistant("reply")
	c := capture("m1", "[Leo Chat] queued behind a turn")
	if got := resolveOne(t, tr, c, "reply"); got.Action != CaptureKeep {
		t.Fatalf("fresh unmatched capture must wait: %+v", got)
	}
	c.DeliveredAt = captureNow.Add(-CaptureWindow - time.Second)
	if got := resolveOne(t, tr, c, "reply"); got.Action != CaptureDrop {
		t.Fatalf("stale unmatched capture must clear: %+v", got)
	}
}

func TestCaptureSkippedWhenToolPostedOrEmpty(t *testing.T) {
	p := "[Leo Chat] hi"
	if got := resolveOne(t, transcript{}.user(p).chatPost().toolResult().assistant("hello"), capture("m1", p), "hello"); got.Action != CaptureDrop {
		t.Fatalf("leo_chat_post since delivery must suppress the capture: %+v", got)
	}
	if got := resolveOne(t, transcript{}.user(p).toolUse(), capture("m1", p), ""); got.Action != CaptureDrop {
		t.Fatalf("an empty final message posts nothing: %+v", got)
	}
}

// A leo_chat_post anywhere in the turn the capture matched suppresses it,
// even when the post came before a second chat prompt folded into that turn.
func TestCaptureToolPostSuppressesTheMatchedTurn(t *testing.T) {
	p1, p2 := "[Leo Chat] first", "[Leo Chat] second"
	tr := transcript{}.user(p1).chatPost().toolResult().user(p2).assistant("Posted both.")
	out, _ := ResolveCaptures(ReadTranscript(tr.write(t)), []Capture{capture("m1", p1), capture("m2", p2)}, "Posted both.", captureNow, time.Time{})
	if len(out) != 2 || out[0].Action != CaptureDrop || out[1].Action != CaptureDrop {
		t.Fatalf("outcomes = %+v; the tool post already answered this turn", out)
	}
}

// A post in an earlier, already settled turn does not suppress a later one.
func TestCaptureToolPostInAnEarlierTurnDoesNotSuppress(t *testing.T) {
	p1, p2 := "[Leo Chat] first", "[Leo Chat] second"
	tr := transcript{}.user(p1).chatPost().toolResult().assistant("Posted.").user(p2).assistant("Plain answer.")
	if got := resolveOne(t, tr, capture("m2", p2), "Plain answer."); got.Action != CapturePost || got.Text != "Plain answer." {
		t.Fatalf("outcome = %+v", got)
	}
}

func TestCaptureTwoChatPromptsInOneTurnPostOnce(t *testing.T) {
	p1, p2 := "[Leo Chat] first", "[Leo Chat] second"
	tr := transcript{}.user(p1).assistant("thinking").user(p2).assistant("Both done.")
	out, _ := ResolveCaptures(ReadTranscript(tr.write(t)), []Capture{capture("m1", p1), capture("m2", p2)}, "Both done.", captureNow, time.Time{})
	if len(out) != 2 || out[0].Action != CaptureDrop || out[1].Action != CapturePost || out[1].Text != "Both done." {
		t.Fatalf("outcomes = %+v", out)
	}
}

func TestCaptureUsesLastOccurrenceOfARepeatedPrompt(t *testing.T) {
	p := "[Leo Chat] ok"
	tr := transcript{}.user(p).assistant("first answer").user("other").assistant("x").user(p).assistant("second answer")
	if got := resolveOne(t, tr, capture("m1", p), ""); got.Action != CapturePost || got.Text != "second answer" {
		t.Fatalf("outcome = %+v", got)
	}
}

func TestCaptureRepeatedPromptsClaimDistinctOccurrences(t *testing.T) {
	p := "[Leo Chat] ok"
	t0 := captureNow.Add(-time.Minute)
	first := Capture{MessageID: "m1", Agent: "assistant", Prompt: p, DeliveredAt: t0}
	// The second "ok" is delivered while the first still waits its turn.
	second := Capture{MessageID: "m2", Agent: "assistant", Prompt: p, DeliveredAt: t0.Add(200 * time.Millisecond)}
	occ1, occ2 := t0.Add(500*time.Millisecond), t0.Add(10*time.Second)
	// Yesterday's "ok" is history; only the first of today's has run.
	tr := transcript{}.userAt(p, captureNow.Add(-24*time.Hour)).assistant("old answer").
		userAt(p, occ1).assistant("first answer")
	out, mark := ResolveCaptures(ReadTranscript(tr.write(t)), []Capture{first, second}, "first answer", captureNow, time.Time{})
	if out[0].Action != CapturePost || out[0].Text != "first answer" || out[1].Action != CaptureKeep || !mark.Equal(occ1) {
		t.Fatalf("outcomes = %+v, mark %v", out, mark)
	}
	// Then the second runs; it answers the second message, not the first
	// occurrence that the cleared capture already answered.
	tr = tr.userAt(p, occ2).assistant("second answer")
	out, _ = ResolveCaptures(ReadTranscript(tr.write(t)), []Capture{second}, "second answer", captureNow, mark)
	if out[0].Action != CapturePost || out[0].Text != "second answer" {
		t.Fatalf("second outcome = %+v", out)
	}
	// Both already in the transcript at one Stop: the reply is the second's.
	out, _ = ResolveCaptures(ReadTranscript(tr.write(t)), []Capture{first, second}, "second answer", captureNow, time.Time{})
	if out[0].Action != CaptureDrop || out[1].Action != CapturePost || out[1].Text != "second answer" {
		t.Fatalf("both-present outcomes = %+v", out)
	}
}

func TestReadTranscriptMissingFileIsEmpty(t *testing.T) {
	if got := ReadTranscript(filepath.Join(t.TempDir(), "missing.jsonl")); len(got) != 0 {
		t.Fatalf("entries = %+v", got)
	}
}

// userOrigin is a prompt carrying Claude's origin record.
func (tr transcript) userOrigin(text string, origin map[string]any) transcript {
	return append(tr, line(map[string]any{"type": "user", "origin": origin, "message": map[string]any{"role": "user", "content": text}}))
}

// Prompts a plugin or the harness submits on its own (a leo-bridge dispatch
// notification, a task notification) do not supersede a pending capture;
// a plugin prompt sent as the user still does, ending the reply before it.
func TestCapturePluginAndTaskNotificationsDoNotSupersede(t *testing.T) {
	p := "[Leo Chat] what next"
	for _, tc := range []struct {
		name string
		tr   transcript
		want string // the posted reply
	}{
		{"bridge notification", transcript{}.user(p).assistant("Scanning.").
			userOrigin("The leo-bridge plugin sent a message:\n[leo] dispatch d-1 done", map[string]any{"kind": "plugin", "name": "leo-bridge"}).
			assistant("Do X next."), "Do X next."},
		{"bridge notification without origin", transcript{}.user(p).assistant("Scanning.").
			user("The leo-bridge plugin sent a message:\n[leo] dispatch d-1 done").assistant("Do X next."), "Do X next."},
		{"task notification origin", transcript{}.user(p).assistant("Scanning.").
			userOrigin("Background job finished.", map[string]any{"kind": "task-notification"}).assistant("Do X next."), "Do X next."},
		{"plugin prompt sent as the user", transcript{}.user(p).assistant("Scanning.").
			userOrigin("[message from web] hi", map[string]any{"kind": "plugin", "name": "leo-bridge", "asUser": true}).assistant("Do X next."), "Scanning."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveOne(t, tc.tr, capture("m1", p), "Do X next.")
			if got.Action != CapturePost || got.Text != tc.want {
				t.Fatalf("outcome = %+v, want %q posted", got, tc.want)
			}
		})
	}
}

// A later Leo Chat prompt owns the reply even when its own capture is no
// longer pending, so the earlier capture posts no partial text.
func TestCaptureLaterChatPromptOwnsTheReplyWithoutItsCapture(t *testing.T) {
	p1, p2 := "[Leo Chat] first", "[Leo Chat] second"
	tr := transcript{}.user(p1).assistant("thinking").user(p2).assistant("Both done.")
	if got := resolveOne(t, tr, capture("m1", p1), "Both done."); got.Action != CaptureDrop {
		t.Fatalf("outcome = %+v", got)
	}
}

// The plugin-prefix fallback is only for transcripts without an origin: a
// prompt Claude records as the user's is a prompt whatever its text.
func TestCapturePluginPrefixWithAUserOriginIsAPrompt(t *testing.T) {
	p := "[Leo Chat] what next"
	for _, origin := range []map[string]any{{"kind": "human"}, {"kind": "plugin", "name": "leo-bridge", "asUser": true}} {
		tr := transcript{}.user(p).assistant("Scanning.").
			userOrigin("The leo-bridge plugin sent a message: is this real?", origin).assistant("Unrelated answer.")
		if got := resolveOne(t, tr, capture("m1", p), "Unrelated answer."); got.Action != CapturePost || got.Text != "Scanning." {
			t.Fatalf("origin %v: outcome = %+v, want the text before the user's prompt", origin, got)
		}
	}
}

// A leo_chat_post in a later, superseding turn answers that turn, not the
// chat capture whose reply came before it.
func TestCaptureToolPostAfterASupersedingPromptDoesNotSuppress(t *testing.T) {
	p := "[Leo Chat] summarise"
	tr := transcript{}.user(p).assistant("Summary: all green.").
		user("deploy it").chatPost().toolResult().assistant("Deployed.")
	if got := resolveOne(t, tr, capture("m1", p), "Deployed."); got.Action != CapturePost || got.Text != "Summary: all green." {
		t.Fatalf("outcome = %+v", got)
	}
}

// Nor does a post in a superseded turn suppress a later chat turn.
func TestCaptureToolPostBeforeASupersedingPromptDoesNotSuppressALaterChat(t *testing.T) {
	p1, p2 := "[Leo Chat] first", "[Leo Chat] second"
	tr := transcript{}.user(p1).chatPost().toolResult().assistant("Posted.").
		user("terminal question").assistant("Terminal answer.").user(p2).assistant("Second answer.")
	out, _ := ResolveCaptures(ReadTranscript(tr.write(t)), []Capture{capture("m1", p1), capture("m2", p2)}, "Second answer.", captureNow, time.Time{})
	if out[0].Action != CaptureDrop || out[0].Reason != reasonToolPosted || out[1].Action != CapturePost || out[1].Text != "Second answer." {
		t.Fatalf("outcomes = %+v", out)
	}
}

// A duplicate answer turn registers no capture, so it must not claim the
// reply a queued chat message is waiting for.
func TestCaptureDuplicateAnswerTurnDoesNotOwnAnEarlierChatReply(t *testing.T) {
	m1 := "[Leo Chat] status?"
	d := "[Leo Chat]\n" + duplicateNote + "\nAnswer: Yes"
	tr := transcript{}.user(m1).assistant("thinking").user(d).assistant("Status: fine.")
	if got := resolveOne(t, tr, capture("m1", m1), "Status: fine."); got.Action != CapturePost || got.Text != "Status: fine." {
		t.Fatalf("outcome = %+v; want the reply posted", got)
	}
}

func TestCaptureDuplicateAnswerTurnAloneIsNotPosted(t *testing.T) {
	d := "[Leo Chat]\n" + duplicateNote + "\nAnswer: Yes"
	tr := transcript{}.user(d).assistant("Already handled.")
	out, _ := ResolveCaptures(ReadTranscript(tr.write(t)), nil, "Already handled.", captureNow, time.Time{})
	if len(out) != 0 {
		t.Fatalf("outcomes = %+v; want none", out)
	}
}
