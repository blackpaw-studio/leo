package turns

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/blackpaw-studio/leo/internal/config"
)

const (
	refPrefix = "refs/leo/turns/"
	refBase   = "base"
	refEnd    = "end"
	// refPreundo present means the turn is undone.
	refPreundo = "preundo"
	// refRestoring, beside a preundo, is there while an undo or redo writes
	// files, and stays when that was interrupted.
	refRestoring = "restoring"
	// refLost, beside a base without an end, marks a turn that can't get one
	// any more: another turn ran after it unrecorded, and the edits of the two
	// can't be told apart. The next recorded start deletes it.
	refLost = "lost"

	metaVersion = 1
	// maxTurns is how many turns an agent keeps.
	maxTurns = 10
)

// Outcome is how a turn ended.
type Outcome string

const (
	OutcomeCompleted   Outcome = "completed"
	OutcomeInterrupted Outcome = "interrupted"
	OutcomeFailed      Outcome = "failed"
	// OutcomeRunning is reported for a turn that hasn't ended; never stored.
	OutcomeRunning Outcome = "running"
)

// Baseline says where a turn's base tree came from.
type Baseline string

const (
	// BaselinePrompt was taken when the turn started.
	BaselinePrompt Baseline = "prompt"
	// BaselinePreviousEnd stands in for a start snapshot that failed or timed
	// out: edits made between the two turns count as this turn's.
	BaselinePreviousEnd Baseline = "previous_end"
)

// baseMeta is the base commit's message: enough to pick a running turn up
// again after a daemon restart.
type baseMeta struct {
	V             int       `json:"v"`
	Seq           int       `json:"seq"`
	Agent         string    `json:"agent"`
	StartedAt     time.Time `json:"started_at"`
	PromptPreview string    `json:"prompt_preview"`
	Baseline      Baseline  `json:"baseline"`
	// Key is the harness's id for the turn, when it has one.
	Key string `json:"key,omitempty"`
	// Root is the work tree the turn ran in. Worktrees of one repo share refs.
	Root string `json:"root"`
	// Expired lists the turns that were undone when this one started: their
	// undo can no longer be redone.
	Expired []int `json:"expired,omitempty"`
	// Missing are the paths the snapshot could not hold.
	Missing []string `json:"missing,omitempty"`
}

// endMeta is the end commit's message.
type endMeta struct {
	V             int       `json:"v"`
	Seq           int       `json:"seq"`
	Agent         string    `json:"agent"`
	StartedAt     time.Time `json:"started_at"`
	EndedAt       time.Time `json:"ended_at"`
	Outcome       Outcome   `json:"outcome"`
	PromptPreview string    `json:"prompt_preview"`
	Baseline      Baseline  `json:"baseline"`
	Shared        bool      `json:"shared"`
	Root          string    `json:"root"`
	Missing       []string  `json:"missing,omitempty"` // as in baseMeta
}

// snap is one snapshot commit and its tree.
type snap struct{ commit, tree string }

// record is one turn as its refs describe it.
type record struct {
	seq                int
	base, end, preundo *snap
	baseMeta           baseMeta
	endMeta            endMeta
	lost, restoring    bool
}

func (r record) undone() bool { return r.preundo != nil }

// history is an agent's stored turns.
type history struct {
	// turns are this work tree's readable turns, oldest first.
	turns []record
	// refs are every ref under the agent's prefix, by seq, readable or not.
	refs map[int][]string
}

// next is the seq a new turn takes.
func (h history) next() int {
	highest := 0
	for seq := range h.refs {
		highest = max(highest, seq)
	}
	return highest + 1
}

func (h history) find(seq int) (record, bool) {
	i := slices.IndexFunc(h.turns, func(r record) bool { return r.seq == seq })
	if i < 0 {
		return record{}, false
	}
	return h.turns[i], true
}

func (h history) newest() (record, bool) {
	if len(h.turns) == 0 {
		return record{}, false
	}
	return h.turns[len(h.turns)-1], true
}

// prune deletes every ref of the seqs below the newest maxTurns.
func (h history) prune() []refUpdate {
	all := slices.Sorted(maps.Keys(h.refs))
	var updates []refUpdate
	for _, seq := range all[:max(0, len(all)-maxTurns)] {
		updates = append(updates, h.drop(seq)...)
	}
	return updates
}

// drop deletes every ref of one turn.
func (h history) drop(seq int) []refUpdate {
	var updates []refUpdate
	for _, ref := range h.refs[seq] {
		updates = append(updates, refUpdate("delete "+ref))
	}
	return updates
}

// refUpdate is one `update-ref --stdin` line.
type refUpdate string

func refName(agent string, seq int, kind string) string {
	return refPrefix + agent + "/" + strconv.Itoa(seq) + "/" + kind
}

// createRef fails the whole transaction if the ref exists.
func createRef(agent string, seq int, kind, commit string) refUpdate {
	return refUpdate("create " + refName(agent, seq, kind) + " " + commit)
}

func deleteRef(agent string, seq int, kind string) refUpdate {
	return refUpdate("delete " + refName(agent, seq, kind))
}

// updateRefs applies updates in one transaction.
func (r *repo) updateRefs(ctx context.Context, updates ...refUpdate) error {
	if len(updates) == 0 {
		return nil
	}
	var in strings.Builder
	for _, u := range updates {
		in.WriteString(string(u) + "\n")
	}
	_, err := r.git(ctx, strings.NewReader(in.String()), "update-ref", "--stdin")
	return err
}

// commitMeta commits tree with meta as its one-line JSON message.
func (r *repo) commitMeta(ctx context.Context, tree string, meta any) (string, error) {
	msg, err := json.Marshal(meta)
	if err != nil {
		return "", fmt.Errorf("encoding turn metadata: %w", err)
	}
	return r.commitTree(ctx, tree, string(msg))
}

// load reads agent's turns. A turn whose refs can't be parsed, or that ran in
// another work tree, is left out but still counts for next and prune.
func (r *repo) load(ctx context.Context, agent string) (history, error) {
	if !config.IsAgentName(agent) {
		return history{}, fmt.Errorf("invalid agent name %q", agent)
	}
	prefix := refPrefix + agent + "/"
	out, err := r.git(ctx, nil, "for-each-ref",
		"--format=%(refname)%00%(objectname)%00%(tree)%00%(contents:subject)", prefix)
	if err != nil {
		return history{}, err
	}
	h := history{refs: map[int][]string{}}
	bySeq := map[int]*record{}
	for line := range strings.Lines(string(out)) {
		fields := strings.SplitN(strings.TrimSuffix(line, "\n"), "\x00", 4)
		if len(fields) != 4 {
			continue
		}
		name, kind, _ := strings.Cut(strings.TrimPrefix(fields[0], prefix), "/")
		seq, err := strconv.Atoi(name)
		if err != nil || seq < 1 {
			continue
		}
		h.refs[seq] = append(h.refs[seq], fields[0])
		if bySeq[seq] == nil {
			bySeq[seq] = &record{seq: seq}
		}
		bySeq[seq].add(kind, &snap{commit: fields[1], tree: fields[2]}, fields[3])
	}
	for _, seq := range slices.Sorted(maps.Keys(bySeq)) {
		if rec := bySeq[seq]; rec.base != nil && rec.baseMeta.Root == r.root {
			h.turns = append(h.turns, *rec)
		}
	}
	return h, nil
}

// add records one ref, ignoring metadata this version can't read.
func (r *record) add(kind string, s *snap, message string) {
	if s.tree == "" {
		return
	}
	switch kind {
	case refBase:
		if json.Unmarshal([]byte(message), &r.baseMeta) == nil && r.baseMeta.V == metaVersion {
			r.base = s
		}
	case refEnd:
		if json.Unmarshal([]byte(message), &r.endMeta) == nil && r.endMeta.V == metaVersion {
			r.end = s
		}
	case refPreundo:
		r.preundo = s
	case refRestoring:
		r.restoring = true
	case refLost:
		r.lost = true
	}
}
