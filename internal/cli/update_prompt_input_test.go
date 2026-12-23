package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

func noFlush() error { return nil }

// typeLine feeds one line, then EOF, without blocking the test on a reader.
func typeLine(w *io.PipeWriter, line string) {
	go func() {
		_, _ = io.WriteString(w, line)
		_ = w.Close()
	}()
}

func TestStdinAskerLeavesLaterInputForTheNextReader(t *testing.T) {
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pr.Close() })
	reader := bufio.NewReader(pr)
	ask := newStdinAsker(reader, io.Discard)

	go func() { _, _ = io.WriteString(pw, "y\n") }()
	if got, err := ask(context.Background(), "first? "); err != nil || got != "y\n" {
		t.Fatalf("ask = %q, %v", got, err)
	}

	typeLine(pw, "n\n")
	if got, err := reader.ReadString('\n'); got != "n\n" {
		t.Fatalf("next reader got %q, %v; want the second line", got, err)
	}
}

func TestDecliningStaleRestartAfterGracefulQuestionRestartsNothing(t *testing.T) {
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pr.Close() })
	reader := bufio.NewReader(pr)
	f := newGracefulFixture(true, "chronicle")
	f.deps.ask = newStdinAsker(reader, io.Discard)

	go func() { _, _ = io.WriteString(pw, "n\n") }()
	if err := f.run(t, gracefulOptions{}); err != nil {
		t.Fatalf("gracefulRestart: %v", err)
	}
	f.wantLog(t, "busy", "restart")

	typeLine(pw, "n\n")
	var out bytes.Buffer
	var restarted []string
	err := promptStaleAgentRestart(twoStale(), 9, &out, reader, true, noFlush,
		func(name string) error { restarted = append(restarted, name); return nil })

	if err != nil || len(restarted) != 0 {
		t.Fatalf("restarted = %v, err = %v; declining must restart nothing", restarted, err)
	}
}

func TestPromptStaleAgentsUnreadableAnswerIsNotConsent(t *testing.T) {
	broken, pw := io.Pipe()
	_ = pw.CloseWithError(errors.New("input/output error"))
	for name, in := range map[string]io.Reader{"EOF": strings.NewReader(""), "read error": broken} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			var restarted []string

			err := promptStaleAgentRestart(twoStale(), 9, &out, bufio.NewReader(in), true, noFlush,
				func(name string) error { restarted = append(restarted, name); return nil })

			if err != nil || len(restarted) != 0 {
				t.Fatalf("restarted = %v, err = %v; want a skip", restarted, err)
			}
			if !strings.Contains(out.String(), "Skipped.") {
				t.Errorf("output does not report the skip: %q", out.String())
			}
		})
	}
}

func TestStdinAskerCancelledQuestionHandsItsReadToTheNext(t *testing.T) {
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pr.Close() })
	ask := newStdinAsker(pr, io.Discard)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := ask(cancelled, "first? "); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ask = %v, want context.Canceled", err)
	}

	typeLine(pw, "w\n")
	if got, err := ask(context.Background(), "second? "); err != nil || got != "w\n" {
		t.Fatalf("ask = %q, %v; want the next line", got, err)
	}
}

func TestPromptStaleAgentsIgnoresInputTypedBeforeThePrompt(t *testing.T) {
	for name, flushErr := range map[string]error{"flushed": nil, "flush failed": errors.New("not a tty")} {
		t.Run(name, func(t *testing.T) {
			pr, pw := io.Pipe()
			t.Cleanup(func() { _ = pr.Close() })
			reader := bufio.NewReader(pr)
			go func() { _, _ = io.WriteString(pw, "\n") }()
			if _, err := reader.Peek(1); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			var restarted []string

			printed := captureStdout(t, func() {
				flush := func() error {
					fmt.Print("<flush>")
					typeLine(pw, "n\n") // typed once the stale input is gone
					return flushErr
				}
				if err := promptStaleAgentRestart(twoStale(), 9, &out, reader, true, flush,
					func(name string) error { restarted = append(restarted, name); return nil }); err != nil {
					t.Errorf("promptStaleAgentRestart: %v", err)
				}
			})

			if len(restarted) != 0 {
				t.Fatalf("an early Enter restarted %v", restarted)
			}
			if !strings.HasPrefix(printed, "<flush>") || !strings.Contains(printed, "Restart them now?") {
				t.Errorf("want the flush before the prompt, printed %q", printed)
			}
		})
	}
}

func TestPromptStaleAgentsDoesNotFlushWithoutATerminal(t *testing.T) {
	var out bytes.Buffer
	flush := func() error { t.Error("flushed a non-interactive input"); return nil }

	err := promptStaleAgentRestart(twoStale(), 9, &out, bufio.NewReader(strings.NewReader("")), false, flush,
		func(string) error { return nil })

	if err != nil {
		t.Fatal(err)
	}
}
