package antigravity

import (
	"bufio"
	"bytes"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/harness"
)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseEventsOK(t *testing.T) {
	res, err := (Antigravity{}).ParseEvents(bytes.NewReader(readFixture(t, "oneshot_ok.json")))
	if err != nil {
		t.Fatal(err)
	}
	want := harness.Result{
		SessionID: "cba03a9c-072f-4dbe-ab56-2f610a22af01",
		Text:      "DONE-AFTER-TOOL",
		Usage:     &harness.Usage{InputTokens: harness.Int64(22), OutputTokens: harness.Int64(14), Turns: harness.Int(1)},
	}
	if !reflect.DeepEqual(res, want) {
		t.Fatalf("got %+v (usage %+v)\nwant %+v", res, res.Usage, want)
	}
}

func TestParseEventsError(t *testing.T) {
	// Combined stdout+stderr, as the headless runner captures it.
	stream := append(readFixture(t, "oneshot_err.stderr"), readFixture(t, "oneshot_err.json")...)
	res, err := (Antigravity{}).ParseEvents(bytes.NewReader(stream))
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || res.SessionID != "c5a3fc41-d6c1-435b-87b5-1bef1bb1ba05" || res.Text != "" {
		t.Fatalf("got %+v", res)
	}
	if len(res.Errors) != 1 || !strings.Contains(res.Errors[0], "Error 500, Message: fake internal error") {
		t.Fatalf("errors = %q", res.Errors)
	}
}

func TestParseEventsSkipsGarbage(t *testing.T) {
	stream := "not json\n{\"unrelated\":true}\n\n" + string(readFixture(t, "oneshot_ok.json")) + "\ntrailing noise"
	res, err := (Antigravity{}).ParseEvents(strings.NewReader(stream))
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "DONE-AFTER-TOOL" || res.IsError {
		t.Fatalf("got %+v", res)
	}
	empty, err := (Antigravity{}).ParseEvents(strings.NewReader("garbage only\n"))
	if err != nil || !reflect.DeepEqual(empty, harness.Result{}) {
		t.Fatalf("garbage-only = %+v, %v", empty, err)
	}
}

func TestUsageFromTranscript(t *testing.T) {
	acc := (Antigravity{}).NewUsageAccumulator()
	feed := func(b []byte) {
		sc := bufio.NewScanner(bytes.NewReader(b))
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			acc.AddLine(append([]byte(nil), sc.Bytes()...))
		}
	}
	tr := readFixture(t, "transcript_tui.jsonl")
	feed(tr)
	feed(tr) // duplicate steps must not double count
	want := &harness.Usage{InputTokens: harness.Int64(55), OutputTokens: harness.Int64(35), Turns: harness.Int(5), ToolCalls: harness.Int(2)}
	if got := acc.Usage(); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v want %+v", got, want)
	}
}

func TestUsageEmpty(t *testing.T) {
	acc := (Antigravity{}).NewUsageAccumulator()
	acc.AddLine([]byte("noise"))
	if u := acc.Usage(); u != nil {
		t.Fatalf("got %+v", u)
	}
}
