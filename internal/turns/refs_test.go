package turns

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/git/gittest"
)

// writeTurns records finished turns whose base and end are the current tree.
func writeTurns(t *testing.T, r *repo, agent string, seqs ...int) {
	t.Helper()
	ctx := context.Background()
	tree := mustSnapshot(t, r)
	var updates []refUpdate
	for _, seq := range seqs {
		base, err := r.commitMeta(ctx, tree, baseMeta{V: metaVersion, Seq: seq, Agent: agent, Root: r.root, PromptPreview: "line \"one\"\nétwo"})
		if err != nil {
			t.Fatal(err)
		}
		end, err := r.commitMeta(ctx, tree, endMeta{V: metaVersion, Seq: seq, Agent: agent, Root: r.root, Outcome: OutcomeCompleted})
		if err != nil {
			t.Fatal(err)
		}
		updates = append(updates, createRef(agent, seq, refBase, base), createRef(agent, seq, refEnd, end))
	}
	if err := r.updateRefs(ctx, updates...); err != nil {
		t.Fatal(err)
	}
}

// upTo is 1 to n.
func upTo(n int) []int {
	seqs := make([]int, n)
	for i := range seqs {
		seqs[i] = i + 1
	}
	return seqs
}

func mustLoad(t *testing.T, r *repo, agent string) history {
	t.Helper()
	h, err := r.load(context.Background(), agent)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func seqs(h history) string {
	var out []string
	for _, r := range h.turns {
		out = append(out, fmt.Sprint(r.seq))
	}
	return strings.Join(out, " ")
}

func TestTurnsRoundTripThroughRefs(t *testing.T) {
	t.Parallel()
	r := mustOpen(t, newRepo(t))
	writeTurns(t, r, "alpha", 1)
	writeTurns(t, r, "alpha-two", 5)

	h := mustLoad(t, r, "alpha")

	if seqs(h) != "1" || h.next() != 2 {
		t.Fatalf("turns = %q next %d, want only alpha's turn 1", seqs(h), h.next())
	}
	got := h.turns[0]
	if got.baseMeta.PromptPreview != "line \"one\"\nétwo" || got.endMeta.Outcome != OutcomeCompleted {
		t.Errorf("metadata = %+v / %+v", got.baseMeta, got.endMeta)
	}
	if want := gittest.Run(t, r.root, "rev-parse", "refs/leo/turns/alpha/1/end"); got.end.commit != want || len(want) != 40 {
		t.Errorf("end commit = %q, want the full id %q", got.end.commit, want)
	}
	if want := gittest.Run(t, r.root, "rev-parse", "refs/leo/turns/alpha/1/end^{tree}"); got.end.tree != want {
		t.Errorf("end tree = %q, want %q", got.end.tree, want)
	}
	if empty := mustLoad(t, r, "nobody"); empty.next() != 1 {
		t.Errorf("a new agent starts at %d, want 1", empty.next())
	}
}

func TestPruneKeepsNewestTen(t *testing.T) {
	t.Parallel()
	r := mustOpen(t, newRepo(t))
	writeTurns(t, r, "alpha", upTo(12)...)
	writeTurns(t, r, "beta", 1)

	if err := r.updateRefs(context.Background(), mustLoad(t, r, "alpha").prune()...); err != nil {
		t.Fatal(err)
	}

	h := mustLoad(t, r, "alpha")
	if want := "3 4 5 6 7 8 9 10 11 12"; seqs(h) != want || h.next() != 13 {
		t.Errorf("turns = %q next %d, want %q next 13", seqs(h), h.next(), want)
	}
	if got := seqs(mustLoad(t, r, "beta")); got != "1" {
		t.Errorf("beta's turns = %q, want them untouched", got)
	}
}

// Worktrees share refs: a name reused in another one must not offer to undo
// the first one's turns there.
func TestTurnsOfAnotherWorktreeAreHidden(t *testing.T) {
	t.Parallel()
	dir := newRepo(t)
	linked := filepath.Join(t.TempDir(), "linked")
	gittest.Run(t, dir, "worktree", "add", "-q", linked)
	writeTurns(t, mustOpen(t, dir), "alpha", 4)

	h := mustLoad(t, mustOpen(t, linked), "alpha")

	if len(h.turns) != 0 || h.next() != 5 {
		t.Errorf("turns = %q next %d, want none and next 5", seqs(h), h.next())
	}
}

func TestUnreadableTurnIsSkippedButCounted(t *testing.T) {
	t.Parallel()
	r := mustOpen(t, newRepo(t))
	writeTurns(t, r, "alpha", 1)
	gittest.Run(t, r.root, "update-ref", "refs/leo/turns/alpha/7/base", "HEAD")

	h := mustLoad(t, r, "alpha")

	if seqs(h) != "1" || h.next() != 8 {
		t.Errorf("turns = %q next %d, want 1 and next 8", seqs(h), h.next())
	}
}
