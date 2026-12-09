package main

// The claude-shaped TUI (FAKECLAUDE_TUI=claude) is a stand-in for an
// unbridged interactive claude: Claude Code's ❯ composer box, a live spinner
// while a turn runs, its hooks loaded from --settings, and a session
// transcript. A line typed while a turn runs is queued as claude queues a
// mid-turn prompt: its UserPromptSubmit fires under the running turn's
// prompt_id, the transcript records it enqueued and then absorbed mid-turn,
// and the running turn's single Stop answers it too ("… STEER: <text>").

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	claudeTUIRule      = "────────────────────────────────────────"
	claudeTUISpinner   = "✶ Working… (esc to interrupt)"
	claudeTUIQueued    = "Press up to edit queued messages"
	claudeTUIHistory   = 12
	claudeTUIBoolFlags = " --dangerously-skip-permissions --strict-mcp-config --verbose --remote-control --fork-session --interactive "
)

type claudeTUI struct {
	hooks      map[string][]string
	session    string
	transcript string
	cwd        string
	delay      time.Duration

	turn     int
	promptID string
	prompt   string
	busy     bool
	queued   []string
	history  []string
}

// runClaudeTUI runs the claude-shaped TUI until stdin closes.
func runClaudeTUI(args []string) {
	t := newClaudeTUI(args)
	lines := make(chan string)
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
		for sc.Scan() {
			lines <- strings.NewReplacer("\x1b[200~", "", "\x1b[201~", "").Replace(sc.Text())
		}
		close(lines)
	}()
	var done <-chan time.Time
	if opening := claudePositional(args); opening != "" {
		done = t.start(opening)
	} else {
		t.render()
	}
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				t.fire("SessionEnd", nil)
				return
			}
			line = strings.TrimSpace(line)
			switch {
			case line == "":
				t.render()
			case t.busy:
				t.enqueue(line)
			default:
				done = t.start(line)
			}
		case <-done:
			done = nil
			t.stop()
		}
	}
}

func newClaudeTUI(args []string) *claudeTUI {
	values := claudeFlagValues(args)
	session := firstNonEmpty(values["--session-id"], values["--resume"], "fake-session")
	cwd, _ := os.Getwd()
	ms, _ := strconv.Atoi(os.Getenv("FAKECLAUDE_REPLY_DELAY_MS"))
	return &claudeTUI{
		hooks:      claudeSettingsHooks(values["--settings"]),
		session:    session,
		transcript: filepath.Join(os.TempDir(), fmt.Sprintf("fakeclaude-%d-%s.jsonl", os.Getpid(), session)),
		cwd:        cwd,
		delay:      time.Duration(ms) * time.Millisecond,
	}
}

// start submits prompt as a new turn and returns when it will stop.
func (t *claudeTUI) start(prompt string) <-chan time.Time {
	t.turn++
	t.promptID = fmt.Sprintf("fake-prompt-%d-%d", os.Getpid(), t.turn)
	t.prompt, t.busy, t.queued = prompt, true, nil
	t.history = append(t.history, "> "+truncate(prompt, 60))
	appendJSONL(t.transcript, map[string]any{"type": "user", "promptId": t.promptID, "message": map[string]any{"role": "user", "content": prompt}})
	t.render()
	t.fire("UserPromptSubmit", map[string]any{"prompt": prompt})
	return time.After(t.delay)
}

// enqueue queues a prompt typed mid-turn, as claude does: its submit fires
// under the running turn's prompt_id, and the turn absorbs it.
func (t *claudeTUI) enqueue(prompt string) {
	t.queued = append(t.queued, prompt)
	appendJSONL(t.transcript, map[string]any{"type": "queue-operation", "operation": "enqueue", "content": prompt})
	t.render()
	t.fire("UserPromptSubmit", map[string]any{"prompt": prompt})
}

// stop ends the running turn with one Stop that also answers every prompt
// it absorbed.
func (t *claudeTUI) stop() {
	reply := "FAKE-REPLY: " + truncate(t.prompt, 80)
	for _, q := range t.queued {
		appendJSONL(t.transcript, map[string]any{"type": "queue-operation", "operation": "remove", "content": q, "reason": "absorbed_mid_turn"})
		appendJSONL(t.transcript, map[string]any{"type": "attachment", "attachment": map[string]any{"type": "queued_command", "prompt": q}})
		reply += " STEER: " + q
	}
	appendJSONL(t.transcript, map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": reply}}}})
	t.busy, t.queued = false, nil
	t.history = append(t.history, "⏺ "+reply)
	t.render()
	t.fire("Stop", map[string]any{"last_assistant_message": reply, "stop_hook_active": false})
}

// render redraws the screen and leaves the cursor in the composer, so tmux
// input echoes where claude would show it.
func (t *claudeTUI) render() {
	var b strings.Builder
	b.WriteString("\x1b[H\x1b[2J")
	history := t.history
	if len(history) > claudeTUIHistory {
		history = history[len(history)-claudeTUIHistory:]
	}
	for _, line := range history {
		b.WriteString(line + "\r\n\r\n")
	}
	composer := "❯ "
	if t.busy {
		b.WriteString(claudeTUISpinner + "\r\n\r\n")
		for _, q := range t.queued {
			b.WriteString("❯ " + truncate(q, 60) + "\r\n")
		}
		if len(t.queued) > 0 {
			composer += claudeTUIQueued
		}
	}
	b.WriteString(claudeTUIRule + "\r\n" + composer + "\r\n" + claudeTUIRule)
	// Back up into the composer row, after the glyph.
	b.WriteString("\x1b[1A\r\x1b[2C")
	fmt.Print(b.String())
}

// fire runs every hook --settings registered for event.
func (t *claudeTUI) fire(event string, extra map[string]any) {
	payload := map[string]any{
		"hook_event_name": event,
		"session_id":      t.session,
		"transcript_path": t.transcript,
		"cwd":             t.cwd,
		"permission_mode": "bypassPermissions",
	}
	if event != "SessionEnd" {
		payload["prompt_id"] = t.promptID
	}
	for k, v := range extra {
		payload[k] = v
	}
	raw, _ := json.Marshal(payload)
	for _, command := range t.hooks[event] {
		cmd := exec.Command("sh", "-c", command)
		cmd.Stdin = strings.NewReader(string(raw))
		cmd.Env = os.Environ()
		if out, err := cmd.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "fakeclaude: %s hook: %v: %s\n", event, err, strings.TrimSpace(string(out)))
		}
	}
}

// claudeFlagValues maps each value-taking flag to its value. --settings may
// repeat, so its values are joined with a NUL.
func claudeFlagValues(args []string) map[string]string {
	values := map[string]string{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") || strings.Contains(a, "=") || strings.Contains(claudeTUIBoolFlags, " "+a+" ") || i+1 >= len(args) {
			continue
		}
		if a == "--settings" && values[a] != "" {
			values[a] += "\x00" + args[i+1]
		} else {
			values[a] = args[i+1]
		}
		i++
	}
	return values
}

// claudePositional is the launch prompt: the last argument that is no flag
// and no flag's value.
func claudePositional(args []string) string {
	prompt := ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			if !strings.Contains(a, "=") && !strings.Contains(claudeTUIBoolFlags, " "+a+" ") {
				i++
			}
			continue
		}
		prompt = a
	}
	return strings.TrimSpace(prompt)
}

// claudeSettingsHooks collects each event's command hooks from every
// --settings value, inline JSON or a settings file.
func claudeSettingsHooks(settings string) map[string][]string {
	hooks := map[string][]string{}
	if settings == "" {
		return hooks
	}
	for _, value := range strings.Split(settings, "\x00") {
		raw := []byte(value)
		if !strings.HasPrefix(strings.TrimSpace(value), "{") {
			data, err := os.ReadFile(value)
			if err != nil {
				continue
			}
			raw = data
		}
		var doc struct {
			Hooks map[string][]struct {
				Hooks []struct {
					Type    string `json:"type"`
					Command string `json:"command"`
				} `json:"hooks"`
			} `json:"hooks"`
		}
		if json.Unmarshal(raw, &doc) != nil {
			continue
		}
		for event, groups := range doc.Hooks {
			for _, group := range groups {
				for _, h := range group.Hooks {
					if h.Type == "command" && h.Command != "" {
						hooks[event] = append(hooks[event], h.Command)
					}
				}
			}
		}
	}
	return hooks
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
