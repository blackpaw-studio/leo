package turns

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

var (
	// ErrNotFound reports an unknown agent or turn.
	ErrNotFound = errors.New("not found")
	// ErrRunning reports a turn that has no end snapshot yet.
	ErrRunning = errors.New("the turn is still running")
)

// Turn is one recorded turn as the API shows it.
type Turn struct {
	Seq           int        `json:"seq"`
	PromptPreview string     `json:"prompt_preview"`
	StartedAt     time.Time  `json:"started_at"`
	EndedAt       *time.Time `json:"ended_at,omitempty"`
	Outcome       Outcome    `json:"outcome"`
	Baseline      Baseline   `json:"baseline"`
	// FilesChanged, Additions and Deletions are zero while the turn runs.
	FilesChanged int  `json:"files_changed"`
	Additions    int  `json:"additions"`
	Deletions    int  `json:"deletions"`
	Undoable     bool `json:"undoable"`
	Undone       bool `json:"undone"`
	Redoable     bool `json:"redoable"`
	Shared       bool `json:"shared"`
	// BaselineCommit and EndCommit are full object ids. EndCommit is absent
	// while the turn runs.
	BaselineCommit string `json:"baseline_commit"`
	EndCommit      string `json:"end_commit,omitempty"`
}

// List is an agent's recent turns, newest first.
type List struct {
	Supported bool   `json:"supported"`
	Reason    Reason `json:"reason,omitempty"`
	// Root is the work tree's absolute path, which the turns' paths are
	// relative to.
	Root  string `json:"root,omitempty"`
	Turns []Turn `json:"turns"`
}

// maxCachedCounts bounds the diff counts kept in memory.
const maxCachedCounts = 4096

type diffCounts struct{ files, additions, deletions int }

// List returns agent's recent turns. An agent without turn snapshots is not an
// error: the list says why.
func (s *Service) List(ctx context.Context, agent string) (List, error) {
	r, err := s.openAgent(ctx, agent)
	var unsupported *UnsupportedError
	if errors.As(err, &unsupported) {
		return List{Reason: unsupported.Reason, Turns: []Turn{}}, nil
	}
	if err != nil {
		return List{}, err
	}
	h, err := r.load(ctx, agent)
	if err != nil {
		return List{}, err
	}
	list := List{Supported: true, Root: r.root, Turns: []Turn{}}
	for _, rec := range slices.Backward(h.turns[max(0, len(h.turns)-maxTurns):]) {
		if rec.lost {
			continue
		}
		turn, err := s.describe(ctx, r, agent, h, rec)
		if err != nil {
			return List{}, err
		}
		list.Turns = append(list.Turns, turn)
	}
	return list, nil
}

// supported finds a known agent that has turn snapshots.
func (s *Service) supported(agent string) (AgentInfo, error) {
	info, ok, err := s.Agents.Lookup(agent)
	if err != nil {
		return AgentInfo{}, fmt.Errorf("looking up agent: %w", err)
	}
	if !ok {
		return AgentInfo{}, fmt.Errorf("agent %q: %w", agent, ErrNotFound)
	}
	return info, info.unsupported()
}

// openAgent opens that agent's work tree.
func (s *Service) openAgent(ctx context.Context, agent string) (*repo, error) {
	info, err := s.supported(agent)
	if err != nil {
		return nil, err
	}
	return openRepo(ctx, s.Runner, info.Workspace, s.Logf)
}

// describe is one turn of h for the API.
func (s *Service) describe(ctx context.Context, r *repo, agent string, h history, rec record) (Turn, error) {
	base := rec.baseMeta
	turn := Turn{
		Seq: rec.seq, PromptPreview: base.PromptPreview, StartedAt: base.StartedAt, Baseline: base.Baseline,
		Outcome: OutcomeRunning, BaselineCommit: rec.base.commit,
		Undone: rec.undone(), Undoable: rec.seq == undoableSeq(h.turns), Redoable: rec.seq == redoableSeq(h.turns),
	}
	if rec.end == nil {
		turn.Shared = s.runningShared(agent, rec.seq)
		return turn, nil
	}
	counts, err := s.counts(ctx, r, rec)
	if err != nil {
		return Turn{}, err
	}
	if turn.Undoable {
		if turn.Undoable, err = r.writable(ctx, rec); err != nil {
			return Turn{}, err
		}
	}
	ended := rec.endMeta.EndedAt
	turn.EndedAt, turn.Outcome, turn.Shared, turn.EndCommit = &ended, rec.endMeta.Outcome, rec.endMeta.Shared, rec.end.commit
	turn.FilesChanged, turn.Additions, turn.Deletions = counts.files, counts.additions, counts.deletions
	return turn, nil
}

// runningShared is the open turn's shared flag so far; true for a turn a
// previous daemon left open.
func (s *Service) runningShared(agent string, seq int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.agents[agent]
	return st == nil || st.open == nil || st.open.seq != seq || st.open.shared
}

// counts sums a finished turn's changes. Both commits are immutable, so the
// result is cached.
func (s *Service) counts(ctx context.Context, r *repo, rec record) (diffCounts, error) {
	key := [2]string{rec.base.commit, rec.end.commit}
	s.mu.Lock()
	c, ok := s.countCache[key]
	s.mu.Unlock()
	if ok {
		return c, nil
	}
	files, err := r.changedFiles(ctx, rec.base.commit, rec.end.commit)
	if err != nil {
		return diffCounts{}, err
	}
	for _, f := range files {
		c.files++
		c.additions += f.Additions
		c.deletions += f.Deletions
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.countCache) >= maxCachedCounts {
		clear(s.countCache)
	}
	s.countCache[key] = c
	return c, nil
}
