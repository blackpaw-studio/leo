package consult

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// errSteerNotInTranscript is a transcript that never queued the steer: too
// early, or not this session's, so it cannot say how the steer ran.
var errSteerNotInTranscript = errors.New("steer not queued in the transcript")

// steerQueueLine is the part of a claude transcript line that records a
// prompt queued while a turn ran: its queue operations, and the attachment
// that carries it into the turn at a tool boundary.
type steerQueueLine struct {
	Type       string `json:"type"`
	Operation  string `json:"operation"`
	Content    string `json:"content"`
	Reason     string `json:"reason"`
	Attachment *struct {
		Type   string          `json:"type"`
		Prompt json.RawMessage `json:"prompt"`
	} `json:"attachment"`
}

// steerFoldedInTranscript reports whether the steer text, queued into a
// running turn, was folded into it at a tool boundary (Claude Code writes
// a queued_command attachment for it, and removes it from the queue as
// absorbed_mid_turn), rather than drained as the next turn after it ended
// (dequeued, then a user line). Only what follows the text's last enqueue
// counts. Texts are compared whitespace-normalized, as submits are. A
// transcript that never queued the text is errSteerNotInTranscript.
func steerFoldedInTranscript(read TranscriptReader, path, text string) (bool, error) {
	want := normalizePrompt(text)
	queued, folded := false, false
	err := eachTranscriptLine(read, path, func(raw []byte) {
		var line steerQueueLine
		if json.Unmarshal(raw, &line) != nil {
			return
		}
		switch {
		case line.Type == "queue-operation" && line.Operation == "enqueue" && normalizePrompt(line.Content) == want:
			queued, folded = true, false
		case line.Type == "queue-operation" && line.Operation == "remove" && line.Reason == "absorbed_mid_turn" && normalizePrompt(line.Content) == want:
			folded = queued
		case line.Type == "attachment" && line.Attachment != nil && line.Attachment.Type == "queued_command" && normalizePrompt(attachmentPrompt(line.Attachment.Prompt)) == want:
			folded = queued
		}
	})
	if err != nil {
		return false, err
	}
	if !queued {
		return false, errSteerNotInTranscript
	}
	return folded, nil
}

// attachmentPrompt is a queued_command's prompt: a string, or content blocks
// whose text is joined.
func attachmentPrompt(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var b bytes.Buffer
	for _, block := range blocks {
		if block.Type == "text" {
			b.WriteString(block.Text)
			b.WriteByte(' ')
		}
	}
	return b.String()
}

// eachTranscriptLine calls fn with each line of the transcript at path, the
// last one even without a trailing newline. A missing transcript is
// fs.ErrNotExist.
func eachTranscriptLine(read TranscriptReader, path string, fn func([]byte)) error {
	var offset int64
	var partial []byte
	for {
		data, size, err := read(path, offset)
		if err != nil {
			return err
		}
		offset += int64(len(data))
		buf := append(append([]byte(nil), partial...), data...)
		for {
			i := bytes.IndexByte(buf, '\n')
			if i < 0 {
				break
			}
			fn(buf[:i])
			buf = buf[i+1:]
		}
		if len(buf) > maxTranscriptLine {
			buf = nil
		}
		partial = append([]byte(nil), buf...)
		if len(data) == 0 || offset >= size {
			break
		}
	}
	if len(partial) > 0 {
		fn(partial)
	}
	return nil
}

// steerFolds says, per riding steer (by turn id), whether the Stop being
// reported ended the turn it steered with the steer folded in (true) or
// drained to run next (false). A steer it has no word on folds.
type steerFolds map[string]bool

// readSteerFolds reads, for a claude shell-hook Stop, how each steer riding
// a turn ran, from the session's transcript. It reads files, so it runs
// before the report takes the dispatcher's lock; a bridged Stop names its
// folded steers itself. A transcript that cannot say folds the steer (and
// is logged): it then resolves with this Stop rather than hanging open.
func (d *Dispatcher) readSteerFolds(s *runState, raw json.RawMessage) steerFolds {
	var p struct {
		Event  string `json:"hook_event_name"`
		Path   string `json:"transcript_path"`
		Bridge string `json:"bridge_turn_id"`
	}
	if json.Unmarshal(raw, &p) != nil || normalizeHookEvent(p.Event) != "stop" || p.Bridge != "" {
		return nil
	}
	d.mu.Lock()
	riding := map[string]string{}
	for _, t := range s.record.Turns {
		if t.ridingSteer() {
			riding[t.TurnID] = t.Text
		}
	}
	path, read, id := p.Path, d.liveUsage.read, s.record.ID
	if path == "" {
		path = s.live.transcriptPath
	}
	d.mu.Unlock()
	if len(riding) == 0 {
		return nil
	}
	folds := steerFolds{}
	for turnID, text := range riding {
		folded, err := true, error(nil)
		switch {
		case path == "" || read == nil:
			err = fs.ErrNotExist
		default:
			folded, err = steerFoldedInTranscript(read, path, text)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "dispatch %s: steer %s: transcript cannot say how it ran (%v); resolving it with this Stop\n", id, turnID, err)
			folded = true
		}
		folds[turnID] = folded
	}
	return folds
}
