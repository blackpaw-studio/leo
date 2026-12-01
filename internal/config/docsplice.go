package config

import (
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// spliceDoc renders a docPatch as the original text with only the changed
// entries rewritten. It descends into every mapping the merge recursed into,
// so an edit deep in one template touches only that template's changed
// lines; an entry it cannot descend into is re-encoded whole. Deleted entries
// go with their head comment and one adjacent blank line, added ones follow
// the mapping's last remaining entry. It reports false for CRLF text and for
// a structure it cannot map (see mapEntries).
func spliceDoc(p docPatch) ([]byte, bool) {
	if p.crlf {
		return nil, false
	}
	s := &splicer{lines: slices.Clone(p.lines), indent: p.indent, recursed: p.recursed}
	if !s.mapping(p.orig, p.merged, 0) {
		return nil, false
	}
	return []byte(s.apply()), true
}

// splicer collects line edits against the original text. Edits never
// overlap: a nested mapping's edits lie inside an entry its parent keeps.
type splicer struct {
	lines    []string
	indent   int
	recursed map[*yaml.Node]bool
	edits    []lineEdit
}

// lineEdit replaces lines [start, end] (inclusive) with repl; end < start
// inserts repl before line start. depth orders insertions at one position.
type lineEdit struct {
	start, end int
	repl       []string
	depth      int
}

func (e lineEdit) insertion() bool { return e.end < e.start }

// mapping records the edits that turn orig's lines into merged.
func (s *splicer) mapping(orig, merged *yaml.Node, depth int) bool {
	entries, ok := mapEntries(s.lines, orig)
	if !ok {
		return false
	}
	origKeys := map[*yaml.Node]bool{}
	for i := 0; i < len(orig.Content); i += 2 {
		origKeys[orig.Content[i]] = true
	}
	kept := map[*yaml.Node]*yaml.Node{}
	var added []*yaml.Node
	for i := 0; i+1 < len(merged.Content); i += 2 {
		key, val := merged.Content[i], merged.Content[i+1]
		if origKeys[key] {
			kept[key] = val
		} else {
			added = append(added, key, val)
		}
	}
	lastKept := -1
	for i, entry := range entries {
		key, origVal := orig.Content[2*i], orig.Content[2*i+1]
		val, ok := kept[key]
		if !ok {
			s.remove(entries, i)
			continue
		}
		lastKept = i
		if val == origVal {
			continue
		}
		if s.recursed[val] && isBlockMapping(origVal) {
			mark := len(s.edits)
			if s.mapping(origVal, val, depth+1) {
				continue
			}
			s.edits = s.edits[:mark]
		}
		if !s.replace(entry, key, val, depth) {
			return false
		}
	}
	if len(added) == 0 {
		return true
	}
	if lastKept < 0 {
		return false
	}
	return s.insert(entries, lastKept, added, depth)
}

func isBlockMapping(n *yaml.Node) bool {
	return n.Kind == yaml.MappingNode && n.Style&yaml.FlowStyle == 0 && len(n.Content) > 0
}

// replace re-encodes one entry in place, keeping the comments written inside
// its lines (its head comment lines above stay where they are).
func (s *splicer) replace(entry entryRange, key, val *yaml.Node, depth int) bool {
	entryText := strings.Join(s.lines[entry.keyLine:entry.end+1], "")
	k := *key
	k.HeadComment, k.FootComment = "", ""
	k.LineComment = ownComment(key.LineComment, entryText)
	repl, ok := encodeEntryLines(&k, keepOwnComments(val, entryText), entry.col, s.indent)
	if !ok {
		return false
	}
	s.edits = append(s.edits, lineEdit{start: entry.keyLine, end: entry.end, repl: repl, depth: depth})
	return true
}

// remove deletes entry i with its head comment and one adjacent blank line:
// the one after it when another entry of the mapping follows, else the one
// before, so the separator after the mapping survives.
func (s *splicer) remove(entries []entryRange, i int) {
	entry := entries[i]
	start, end := entry.start, entry.end
	after := end+1 < len(s.lines) && isBlankLine(s.lines[end+1]) && !s.claimed(end+1)
	before := start > 0 && isBlankLine(s.lines[start-1]) && !s.claimed(start-1)
	switch {
	case after && (i+1 < len(entries) || !before):
		end++
	case before:
		start--
	}
	s.edits = append(s.edits, lineEdit{start: start, end: end})
}

// claimed reports whether a recorded edit already replaces line i.
func (s *splicer) claimed(i int) bool {
	return slices.ContainsFunc(s.edits, func(e lineEdit) bool { return !e.insertion() && e.start <= i && i <= e.end })
}

// insert appends added entries after entry lastKept, separated by a blank
// line when the mapping's entries are.
func (s *splicer) insert(entries []entryRange, lastKept int, added []*yaml.Node, depth int) bool {
	last := entries[lastKept]
	useBlank := false
	for i := 0; i+1 < len(entries); i++ {
		useBlank = useBlank || slices.ContainsFunc(s.lines[entries[i].end+1:entries[i+1].start], isBlankLine)
	}
	var repl []string
	for i := 0; i+1 < len(added); i += 2 {
		k := *added[i]
		k.HeadComment, k.LineComment, k.FootComment = "", "", ""
		entry, ok := encodeEntryLines(&k, added[i+1], last.col, s.indent)
		if !ok {
			return false
		}
		if useBlank {
			repl = append(repl, "\n")
		}
		repl = append(repl, entry...)
	}
	if !strings.HasSuffix(s.lines[last.end], "\n") {
		s.lines[last.end] += "\n"
	}
	s.edits = append(s.edits, lineEdit{start: last.end + 1, end: last.end, repl: repl, depth: depth})
	return true
}

// apply performs the edits bottom-up. At one position a replacement goes
// before an insertion, and a shallower insertion before a deeper one, so a
// nested entry lands inside its parent and ahead of the parent's next one.
func (s *splicer) apply() string {
	edits := slices.Clone(s.edits)
	sort.SliceStable(edits, func(i, j int) bool {
		a, b := edits[i], edits[j]
		if a.start != b.start {
			return a.start > b.start
		}
		if a.insertion() != b.insertion() {
			return !a.insertion()
		}
		return a.depth < b.depth
	})
	lines := s.lines
	for _, e := range edits {
		lines = slices.Concat(lines[:e.start], e.repl, lines[e.end+1:])
	}
	return strings.Join(lines, "")
}
