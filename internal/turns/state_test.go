package turns

import "testing"

// rec builds a turn from a spec: "b" has a base, "e" an end, "u" is undone.
func rec(seq int, parts string, expired ...int) record {
	r := record{seq: seq, baseMeta: baseMeta{Seq: seq, Expired: expired}}
	for _, p := range parts {
		s := &snap{commit: "c", tree: "t"}
		switch p {
		case 'b':
			r.base = s
		case 'e':
			r.end = s
		case 'u':
			r.preundo = s
		}
	}
	return r
}

func TestUndoRedoFlags(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		turns              []record
		undoable, redoable int
	}{
		{"no turns", nil, 0, 0},
		{"newest ended turn", []record{rec(1, "be"), rec(2, "be")}, 2, 0},
		{"running turn blocks undo", []record{rec(1, "be"), rec(2, "b")}, 0, 0},
		{"undone newest", []record{rec(1, "be"), rec(2, "beu")}, 1, 2},
		{"undone tail redoes the latest undo first", []record{rec(1, "be"), rec(2, "beu"), rec(3, "beu")}, 1, 2},
		{"everything undone", []record{rec(1, "beu"), rec(2, "beu")}, 0, 1},
		{"new turn expires redo", []record{rec(1, "be"), rec(2, "beu"), rec(3, "b", 2)}, 0, 0},
		{"ended new turn", []record{rec(1, "be"), rec(2, "beu"), rec(3, "be", 2)}, 3, 0},
		{"undoing the new turn does not revive the expired one", []record{rec(1, "be"), rec(2, "beu"), rec(3, "beu", 2)}, 1, 3},
		{"undo past an expired turn", []record{rec(1, "beu"), rec(2, "beu"), rec(3, "beu", 2)}, 0, 1},
		{"an undone turn below a live one is not redoable", []record{rec(1, "beu"), rec(2, "be")}, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := undoableSeq(tc.turns); got != tc.undoable {
				t.Errorf("undoable = %d, want %d", got, tc.undoable)
			}
			if got := redoableSeq(tc.turns); got != tc.redoable {
				t.Errorf("redoable = %d, want %d", got, tc.redoable)
			}
		})
	}
}
