package antigravity

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"testing"
	"testing/fstest"
	"time"

	"github.com/blackpaw-studio/leo/internal/harness"
)

const (
	conversation = "cf0b3460-b48f-4ff8-916b-1f67175cc758"
	transcript   = "home/u/.gemini/antigravity-cli/brain/" + conversation + "/.system_generated/logs/transcript_full.jsonl"
)

func transcriptFS(t *testing.T) fstest.MapFS {
	t.Helper()
	data, err := os.ReadFile("testdata/transcript_full_interactive.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	return fstest.MapFS{transcript: {Data: data}}
}

func readInteractive(t *testing.T, id string, since time.Time) (harness.InteractiveUsage, error) {
	t.Helper()
	ref := harness.UsageRef{SessionID: id, Env: map[string]string{"HOME": "/home/u"}}
	return newUsageReader(transcriptFS(t)).InteractiveUsage(context.Background(), ref, since)
}

func TestInteractiveUsage(t *testing.T) {
	t.Run("totals a real transcript's turns and tokens, and sizes the last turn with its cache reads", func(t *testing.T) {
		got, err := readInteractive(t, conversation, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		u := got.Usage
		if u == nil || *u.InputTokens != 13617+2294 || *u.OutputTokens != 29+21 || *u.Turns != 2 {
			t.Fatalf("usage = %+v", u)
		}
		if got.Model != "gemini-4-hydrogen-low" || got.LastInputTokens == nil || *got.LastInputTokens != 2294+11568 {
			t.Fatalf("model=%q last=%v", got.Model, got.LastInputTokens)
		}
	})

	t.Run("since keeps only the later turn", func(t *testing.T) {
		got, err := readInteractive(t, conversation, time.Date(2026, 11, 30, 1, 51, 0, 0, time.UTC))
		if err != nil {
			t.Fatal(err)
		}
		if *got.Usage.Turns != 1 || *got.Usage.OutputTokens != 21 {
			t.Fatalf("usage = %+v", got.Usage)
		}
	})

	t.Run("a conversation with no transcript is not-exist, and an id cannot name another path", func(t *testing.T) {
		if _, err := readInteractive(t, "abababab-0000", time.Time{}); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("err = %v", err)
		}
		if _, err := readInteractive(t, "../../etc", time.Time{}); err == nil || errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("err = %v", err)
		}
	})
}
