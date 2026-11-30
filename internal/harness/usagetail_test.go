package harness

import (
	"encoding/json"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// countFold counts the lines it is fed, so a test sees exactly what the tail
// handed over.
type countFold struct{ lines []string }

func (f *countFold) AddLine(b []byte) { f.lines = append(f.lines, string(b)) }
func (f *countFold) Result() InteractiveUsage {
	return InteractiveUsage{Model: strings.Join(f.lines, "|")}
}

func tsOfJSON(line []byte) (time.Time, bool) {
	var l struct {
		TS time.Time `json:"ts"`
	}
	if json.Unmarshal(line, &l) != nil || l.TS.IsZero() {
		return time.Time{}, false
	}
	return l.TS, true
}

func tailHarness(t *testing.T, content string) (*JSONLUsage, fstest.MapFS, *int) {
	t.Helper()
	fsys := fstest.MapFS{"s/a.jsonl": {Data: []byte(content)}}
	folds := 0
	return NewJSONLUsage(fsys), fsys, &folds
}

func read(t *testing.T, j *JSONLUsage, since time.Time, folds *int) []string {
	t.Helper()
	var fold *countFold
	res, err := j.Read("s/a.jsonl", since, func() InteractiveFold { *folds++; fold = &countFold{}; return fold }, tsOfJSON)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(res.Model, "|")
}

func TestJSONLUsage(t *testing.T) {
	t.Run("a second read feeds only what was appended", func(t *testing.T) {
		j, fsys, folds := tailHarness(t, "a\nb\n")
		if got := read(t, j, time.Time{}, folds); strings.Join(got, "|") != "a|b" {
			t.Fatalf("first = %v", got)
		}
		fsys["s/a.jsonl"].Data = []byte("a\nb\nc\n")
		if got := read(t, j, time.Time{}, folds); strings.Join(got, "|") != "a|b|c" {
			t.Fatalf("second = %v", got)
		}
		if *folds != 1 {
			t.Fatalf("fold rebuilt %d times; the tail must resume", *folds)
		}
	})

	t.Run("an unterminated last line waits until it is complete", func(t *testing.T) {
		j, fsys, folds := tailHarness(t, "a\nb")
		if got := read(t, j, time.Time{}, folds); strings.Join(got, "|") != "a" {
			t.Fatalf("partial = %v", got)
		}
		fsys["s/a.jsonl"].Data = []byte("a\nbcd\n")
		if got := read(t, j, time.Time{}, folds); strings.Join(got, "|") != "a|bcd" {
			t.Fatalf("completed = %v", got)
		}
	})

	t.Run("lines stamped before since are skipped, within the skew tolerance they count", func(t *testing.T) {
		since := time.Date(2026, 11, 30, 12, 0, 10, 0, time.UTC)
		old := `{"ts":"2026-11-30T12:00:00Z","n":"old"}`
		skewed := `{"ts":"2026-11-30T12:00:09Z","n":"skewed"}`
		fresh := `{"ts":"2026-11-30T12:00:20Z","n":"fresh"}`
		unstamped := `{"n":"plain"}`
		j, _, folds := tailHarness(t, strings.Join([]string{old, skewed, fresh, unstamped}, "\n")+"\n")
		got := read(t, j, since, folds)
		want := []string{skewed, fresh, unstamped}
		if len(got) != 3 {
			t.Fatalf("got %d lines (%v), want %v", len(got), got, want)
		}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Fatalf("got %v want %v", got, want)
		}
	})

	t.Run("a truncated file is read again from the start", func(t *testing.T) {
		j, fsys, folds := tailHarness(t, "aaaa\nbbbb\n")
		read(t, j, time.Time{}, folds)
		fsys["s/a.jsonl"].Data = []byte("z\n")
		if got := read(t, j, time.Time{}, folds); strings.Join(got, "|") != "z" {
			t.Fatalf("after truncate = %v", got)
		}
	})

	t.Run("each since keeps its own totals", func(t *testing.T) {
		a := `{"ts":"2026-11-30T12:00:00Z"}`
		b := `{"ts":"2026-11-30T12:05:00Z"}`
		j, _, folds := tailHarness(t, a+"\n"+b+"\n")
		all := read(t, j, time.Time{}, folds)
		late := read(t, j, time.Date(2026, 11, 30, 12, 4, 0, 0, time.UTC), folds)
		if len(all) != 2 || strings.Join(late, "|") != b {
			t.Fatalf("all=%v late=%v", all, late)
		}
	})

	t.Run("a missing file reports not-exist", func(t *testing.T) {
		j := NewJSONLUsage(fstest.MapFS{})
		_, err := j.Read("nope.jsonl", time.Time{}, func() InteractiveFold { return &countFold{} }, tsOfJSON)
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("err = %v", err)
		}
	})
}
