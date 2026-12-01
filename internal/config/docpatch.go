package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"gopkg.in/yaml.v3"
)

// ErrConfigChanged is returned by Save when the file on disk is no longer the
// one the config was loaded from (another process wrote it in between).
// Nothing is written; the caller reloads and applies its change again.
var ErrConfigChanged = errors.New("config changed on disk since it was loaded; re-run to apply the change on top of it")

// loadOrigin is the leo.yaml a Config was loaded from. Save patches these
// bytes instead of re-marshaling the struct, and refuses to write when the
// file no longer holds them. It is shared by pointer between a Config and its
// copies (localView), so a save updates it for all of them.
type loadOrigin struct {
	// path is the absolute path the config was loaded from.
	path string
	// bytes is leo.yaml as loaded, or as last written by Save.
	bytes []byte
}

// originFor returns c's origin when path is the file it was loaded from;
// a save anywhere else writes the struct as-is.
func (c *Config) originFor(path string) *loadOrigin {
	if c.origin == nil {
		return nil
	}
	abs, err := filepath.Abs(path)
	if err != nil || abs != c.origin.path {
		return nil
	}
	return c.origin
}

// patchLeo returns fresh, the marshaled local view of cfg, applied to the
// leo.yaml cfg was loaded from (see patchDocument). Without an origin at path
// fresh is written as-is.
func patchLeo(path string, view *Config, fresh []byte) ([]byte, error) {
	o := view.originFor(path)
	if o == nil {
		return fresh, nil
	}
	base, err := loadedBase(path, o.bytes, view)
	if err != nil {
		return nil, err
	}
	return patchDocument(path, o.bytes, base, fresh), nil
}

// loadedBase is leoBytes as the save pipeline would marshal it unchanged:
// parsed and re-marshaled, with a follower's empty local keys written back.
// It is the base of the three-way patch, comparable key by key with what
// Save marshals now.
func loadedBase(path string, leoBytes []byte, view *Config) ([]byte, error) {
	loaded, err := parse(path, leoBytes)
	if err != nil {
		return nil, err
	}
	if view.follow != nil && view.follow.cache != nil {
		loaded.localEmpties = fileEmpties(leoBytes)
		return marshalLocal(loaded)
	}
	return yaml.Marshal(loaded)
}

// writeLeo writes data to path, refusing with ErrConfigChanged when the file
// is no longer the one cfg was loaded from. A write that would not change
// the file is skipped, but a mode broader than 0600 is still tightened.
func writeLeo(path string, cfg *Config, data []byte) error {
	o := cfg.originFor(path)
	if o == nil {
		return writeConfigFile(path, data, false)
	}
	if bytes.Equal(data, o.bytes) {
		return tightenMode(path)
	}
	if err := writeConfigFileChecked(path, data, false, unchangedSince(path, o.bytes)); err != nil {
		return err
	}
	o.bytes = bytes.Clone(data)
	return nil
}

// tightenMode makes an existing config file 0600 when its mode is broader,
// as a rewrite would: leo.yaml can hold env secrets. A symlink's target is
// changed; a missing file is left alone.
func tightenMode(path string) error {
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspecting config file: %w", err)
	}
	if fi.Mode().Perm()&^0o600 == 0 {
		return nil
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("tightening config permissions: %w", err)
	}
	return nil
}

// unchangedSince returns a check that path still holds want (a missing file
// holds nothing).
func unchangedSince(path string, want []byte) func() error {
	return func() error {
		cur, err := os.ReadFile(path) //nolint:gosec // the config file being saved
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("re-reading %s: %w", path, err)
		}
		if !bytes.Equal(cur, want) {
			return ErrConfigChanged
		}
		return nil
	}
}

// docPatch is a three-way merge result ready to render: the original lines
// and root mapping, the merged root, and which merged mappings came from
// recursing into an original one.
type docPatch struct {
	doc      *yaml.Node
	orig     *yaml.Node
	merged   *yaml.Node
	recursed map[*yaml.Node]bool
	lines    []string
	indent   int
	crlf     bool
}

// Renderers, tried in order; seams so tests can force the fallbacks.
var (
	spliceDocument = spliceDoc
	encodeDocument = encodeDoc
)

// patchDocument applies the change from base to fresh onto orig, the file's
// text. base is orig as Save would marshal it unchanged and fresh is what it
// marshals now, so a key whose value base and fresh agree on keeps orig's
// text (comments, style, ~ paths, keys this version does not read), a key
// fresh drops is removed, and changed values are rewritten.
//
// The result is the original text with only the changed entries re-encoded
// (spliceDoc); failing that, the merged document re-encoded whole (encodeDoc,
// comments and unknown keys kept, blank lines not); failing that, fresh. Each
// rendering must decode to the merged document and to the same config as
// fresh, or the next one is used.
func patchDocument(path string, orig, base, fresh []byte) []byte {
	if len(bytes.TrimSpace(orig)) == 0 {
		return fresh
	}
	var origDoc, baseDoc, freshDoc yaml.Node
	if yaml.Unmarshal(orig, &origDoc) != nil || yaml.Unmarshal(base, &baseDoc) != nil || yaml.Unmarshal(fresh, &freshDoc) != nil {
		return fresh
	}
	freshRoot := docRoot(&freshDoc)
	origRoot := docRoot(&origDoc)
	if freshRoot == nil {
		return fresh
	}
	if origRoot == nil {
		return patchCommentOnly(path, orig, fresh)
	}
	recursed := map[*yaml.Node]bool{}
	merged := merge3(origRoot, docRoot(&baseDoc), freshRoot, recursed)
	if merged == origRoot && typedEqual(path, orig, fresh) {
		return orig
	}
	p := docPatch{
		doc: &origDoc, orig: origRoot, merged: merged, recursed: recursed,
		lines: splitLinesKeepEnds(string(orig)), indent: detectIndent(orig),
		crlf: bytes.Contains(orig, []byte("\r")),
	}
	for _, render := range []func(docPatch) ([]byte, bool){spliceDocument, encodeDocument} {
		if out, ok := render(p); ok && decodesToNode(out, merged) && typedEqual(path, out, fresh) {
			return out
		}
	}
	return fresh
}

// patchCommentOnly keeps a file of only comments (and blank lines) above
// fresh. Any other non-mapping document has nothing a save could keep.
func patchCommentOnly(path string, orig, fresh []byte) []byte {
	for _, line := range splitLinesKeepEnds(string(orig)) {
		if !isBlankLine(line) && !isCommentLine(line) {
			return fresh
		}
	}
	out := string(orig)
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	out += string(fresh)
	if !typedEqual(path, []byte(out), fresh) {
		return fresh
	}
	return []byte(out)
}

// docRoot is a document's root mapping, nil for anything else.
func docRoot(doc *yaml.Node) *yaml.Node {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil
	}
	return doc.Content[0]
}

// merge3 merges mapping fresh into orig given base, the mapping orig was
// read as. It returns orig itself when nothing changed, and records in
// recursed each new mapping built by recursing into an original one.
func merge3(orig, base, fresh *yaml.Node, recursed map[*yaml.Node]bool) *yaml.Node {
	baseBy, freshBy := mappingIndex(base), mappingIndex(fresh)
	out := *orig
	out.Content = make([]*yaml.Node, 0, len(orig.Content))
	changed := false
	inOrig := map[string]bool{}
	for i := 0; i+1 < len(orig.Content); i += 2 {
		key, val := orig.Content[i], orig.Content[i+1]
		inOrig[key.Value] = true
		b, f := baseBy[key.Value], freshBy[key.Value]
		switch {
		case f == nil && b == nil:
			// A key the config does not read (or reads as empty): kept.
		case f == nil:
			changed = true
			continue
		case b != nil && nodesEqual(b, f):
		case mergeable(val) && f.Kind == yaml.MappingNode && (b == nil || b.Kind == yaml.MappingNode):
			if m := merge3(val, b, f, recursed); m != val {
				changed = true
				recursed[m] = true
				val = m
			}
		default:
			changed = true
			val = withComments(f, val)
		}
		out.Content = append(out.Content, key, val)
	}
	for i := 0; i+1 < len(fresh.Content); i += 2 {
		key, f := fresh.Content[i], fresh.Content[i+1]
		if inOrig[key.Value] {
			continue
		}
		if b := baseBy[key.Value]; b != nil && nodesEqual(b, f) {
			continue // e.g. `tasks: {}`, which the struct always writes
		}
		changed = true
		out.Content = append(out.Content, key, f)
	}
	if !changed {
		return orig
	}
	return &out
}

// mergeable reports whether a changed original value is merged key by key.
// An empty flow mapping (the `tasks: {}` the struct writes) is replaced, so
// its first entries come out in block style.
func mergeable(n *yaml.Node) bool {
	return n.Kind == yaml.MappingNode && (len(n.Content) > 0 || n.Style&yaml.FlowStyle == 0)
}

// mappingIndex maps a mapping's keys to their values; nil-safe.
func mappingIndex(n *yaml.Node) map[string]*yaml.Node {
	out := map[string]*yaml.Node{}
	if n == nil || n.Kind != yaml.MappingNode {
		return out
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		out[n.Content[i].Value] = n.Content[i+1]
	}
	return out
}

// withComments is a copy of fresh carrying orig's comments.
func withComments(fresh, orig *yaml.Node) *yaml.Node {
	c := *fresh
	c.HeadComment, c.LineComment, c.FootComment = orig.HeadComment, orig.LineComment, orig.FootComment
	return &c
}

// decodesToNode reports whether data holds the same data as node.
func decodesToNode(data []byte, node *yaml.Node) bool {
	var got, want any
	if yaml.Unmarshal(data, &got) != nil || node.Decode(&want) != nil {
		return false
	}
	return reflect.DeepEqual(got, want)
}

// typedEqual reports whether two leo.yaml texts load to the same config.
func typedEqual(path string, a, b []byte) bool {
	ca, err := parse(path, a)
	if err != nil {
		return false
	}
	cb, err := parse(path, b)
	if err != nil {
		return false
	}
	same, err := sameYAML(ca, cb)
	return err == nil && same
}

// encodeDoc re-encodes the whole merged document at the file's indentation,
// with CRLF endings when the file had them.
func encodeDoc(p docPatch) ([]byte, bool) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(p.indent)
	doc := *p.doc
	doc.Content = []*yaml.Node{p.merged}
	if err := enc.Encode(&doc); err != nil {
		return nil, false
	}
	if err := enc.Close(); err != nil {
		return nil, false
	}
	out := buf.Bytes()
	if p.crlf {
		out = bytes.ReplaceAll(out, []byte("\n"), []byte("\r\n"))
	}
	return out, true
}
