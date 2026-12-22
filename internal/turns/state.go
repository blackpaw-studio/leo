package turns

import "slices"

// undoableSeq is the turn that may be undone, or 0: the newest one not yet
// undone, once it has ended.
func undoableSeq(turns []record) int {
	for _, r := range slices.Backward(turns) {
		if r.undone() {
			continue
		}
		if r.base == nil || r.end == nil {
			return 0
		}
		return r.seq
	}
	return 0
}

// redoableSeq is the turn whose undo may be redone, or 0: the most recent
// undo, which is the lowest undone turn above every turn still in place. A
// turn that started later expires the undos before it for good, even once it
// is undone itself.
func redoableSeq(turns []record) int {
	expired := map[int]bool{}
	live := 0
	for _, r := range turns {
		for _, seq := range r.baseMeta.Expired {
			expired[seq] = true
		}
		if !r.undone() {
			live = max(live, r.seq)
		}
	}
	for _, r := range turns {
		if r.undone() && r.seq > live && !expired[r.seq] {
			return r.seq
		}
	}
	return 0
}
