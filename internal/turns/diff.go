package turns

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// diffLimits cap the patch text of one TurnDiff.
type diffLimits struct{ file, total int }

var defaultDiffLimits = diffLimits{file: 1 << 20, total: 8 << 20}

// FileStatus is what happened to one file.
type FileStatus string

const (
	StatusAdded       FileStatus = "added"
	StatusModified    FileStatus = "modified"
	StatusDeleted     FileStatus = "deleted"
	StatusRenamed     FileStatus = "renamed"
	StatusTypeChanged FileStatus = "type_changed"
)

// fileStatuses maps git's status letters.
var fileStatuses = map[byte]FileStatus{
	'A': StatusAdded, 'M': StatusModified, 'D': StatusDeleted, 'R': StatusRenamed, 'T': StatusTypeChanged,
}

// FileDiff is one file of a TurnDiff.
type FileDiff struct {
	Path string `json:"path"`
	// OldPath is set for a rename.
	OldPath   string     `json:"old_path,omitempty"`
	Status    FileStatus `json:"status"`
	OldMode   string     `json:"old_mode"`
	NewMode   string     `json:"new_mode"`
	Additions int        `json:"additions"`
	Deletions int        `json:"deletions"`
	Binary    bool       `json:"binary"`
	// Patch is the file's unified diff; Truncated means it was cut, or left
	// out, for size.
	Patch     string `json:"patch"`
	Truncated bool   `json:"truncated"`
}

// TurnDiff is what one turn changed.
type TurnDiff struct {
	Seq            int        `json:"seq"`
	BaselineCommit string     `json:"baseline_commit"`
	EndCommit      string     `json:"end_commit"`
	Files          []FileDiff `json:"files"`
	// Truncated is set when any file's patch is.
	Truncated bool `json:"truncated"`
}

// Diff returns what a finished turn changed.
func (s *Service) Diff(ctx context.Context, agent string, seq int) (TurnDiff, error) {
	r, err := s.openAgent(ctx, agent)
	if err != nil {
		return TurnDiff{}, err
	}
	h, err := r.load(ctx, agent)
	if err != nil {
		return TurnDiff{}, err
	}
	rec, ok := h.find(seq)
	if !ok || rec.lost {
		return TurnDiff{}, fmt.Errorf("turn %d: %w", seq, ErrNotFound)
	}
	if rec.end == nil {
		return TurnDiff{}, ErrRunning
	}
	files, err := r.changedFiles(ctx, rec.base.commit, rec.end.commit)
	if err != nil {
		return TurnDiff{}, err
	}
	files, err = r.withPatches(ctx, rec.base.commit, rec.end.commit, files, s.limits)
	if err != nil {
		return TurnDiff{}, err
	}
	d := TurnDiff{Seq: seq, BaselineCommit: rec.base.commit, EndCommit: rec.end.commit, Files: files}
	for _, f := range files {
		d.Truncated = d.Truncated || f.Truncated
	}
	return d, nil
}

var errDiffOutput = errors.New("unexpected git diff output")

// changedFiles lists the files that differ between two commits, with renames
// paired up and no patches.
func (r *repo) changedFiles(ctx context.Context, from, to string) ([]FileDiff, error) {
	out, err := r.git(ctx, nil, "diff-tree", "-r", "-M", "--raw", "--numstat", "-z",
		"--no-ext-diff", "--no-textconv", from, to)
	if err != nil {
		return nil, err
	}
	fields := nulFields(out)
	next := func() string {
		if len(fields) == 0 {
			return ""
		}
		f := fields[0]
		fields = fields[1:]
		return f
	}
	files := []FileDiff{}
	byPath := map[string]int{}
	// ":<old mode> <new mode> <old id> <new id> <status>", then the path; a
	// rename has both paths.
	for len(fields) > 0 && strings.HasPrefix(fields[0], ":") {
		head := strings.Fields(next()[1:])
		if len(head) != 5 || fileStatuses[head[4][0]] == "" {
			return nil, errDiffOutput
		}
		f := FileDiff{OldMode: head[0], NewMode: head[1], Status: fileStatuses[head[4][0]], Path: next()}
		if f.Status == StatusRenamed {
			f.OldPath, f.Path = f.Path, next()
		}
		byPath[f.Path] = len(files)
		files = append(files, f)
	}
	// "<added>\t<deleted>\t<path>"; a rename has an empty path here and both
	// after it. A binary file counts "-".
	for len(fields) > 0 {
		counts := strings.SplitN(next(), "\t", 3)
		if len(counts) != 3 {
			return nil, errDiffOutput
		}
		path := counts[2]
		if path == "" {
			next()
			path = next()
		}
		i, ok := byPath[path]
		if !ok {
			return nil, errDiffOutput
		}
		files[i].Binary = counts[0] == "-"
		files[i].Additions, _ = strconv.Atoi(counts[0]) // 0 for a binary file
		files[i].Deletions, _ = strconv.Atoi(counts[1])
	}
	return files, nil
}

// nulFields splits NUL-terminated output.
func nulFields(out []byte) []string {
	if len(out) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}

// withPatches returns files with their patches, read from one diff whose
// sections come in the same order.
func (r *repo) withPatches(ctx context.Context, from, to string, files []FileDiff, limits diffLimits) ([]FileDiff, error) {
	split := &patchSplitter{files: append([]FileDiff{}, files...), limits: limits, file: -1}
	cmd := r.cmd(nil, nil, "diff-tree", "-r", "-p", "-M", "-U3", "--full-index", "--no-color", "--submodule=short",
		"--no-ext-diff", "--no-textconv", "--src-prefix=a/", "--dst-prefix=b/", from, to)
	if err := r.runner.Stream(ctx, cmd, split.read); err != nil {
		return nil, err
	}
	return split.finish(), nil
}

// patchSplitter hands each section of a multi-file patch to its file, within
// the limits.
type patchSplitter struct {
	files  []FileDiff
	limits diffLimits
	file   int // the file being read; -1 before the first
	// second is set in the second section of a type change, which git shows as
	// a deletion and a creation.
	second bool
	patch  bytes.Buffer
	total  int
	// spent is set once the total limit cut a patch: nothing after it fits.
	spent bool
}

const patchReadBuffer = 64 << 10

// sectionStart begins each file's section. Lines inside a hunk start with a
// space, "+", "-" or "\", so it can't occur in content.
var sectionStart = []byte("diff --git ")

func (p *patchSplitter) read(out io.Reader) error {
	in := bufio.NewReaderSize(out, patchReadBuffer)
	lineStart := true
	mark := 0 // the patch's length at the start of the current line
	for !p.spent {
		chunk, err := in.ReadSlice('\n')
		if errors.Is(err, io.EOF) && len(chunk) == 0 {
			return nil
		}
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) && !errors.Is(err, io.EOF) {
			return err
		}
		if lineStart {
			if bytes.HasPrefix(chunk, sectionStart) {
				if err := p.nextSection(); err != nil {
					return err
				}
			}
			mark = p.patch.Len()
		}
		lineStart = chunk[len(chunk)-1] == '\n'
		if p.file < 0 {
			return errDiffOutput
		}
		p.add(chunk, mark)
	}
	return nil
}

// add appends part of a line that began at mark, or cuts the patch there when
// a limit is reached.
func (p *patchSplitter) add(chunk []byte, mark int) {
	f := &p.files[p.file]
	if f.Truncated {
		return
	}
	size := p.patch.Len() + len(chunk)
	overTotal := p.total+size > p.limits.total
	if size > p.limits.file || overTotal {
		p.patch.Truncate(mark)
		f.Truncated = true
		p.spent = overTotal
		return
	}
	p.patch.Write(chunk)
}

func (p *patchSplitter) nextSection() error {
	if p.file >= 0 && p.files[p.file].Status == StatusTypeChanged && !p.second {
		p.second = true
		return nil
	}
	p.closeFile()
	p.second = false
	p.file++
	if p.file >= len(p.files) {
		return errDiffOutput
	}
	return nil
}

func (p *patchSplitter) closeFile() {
	if p.file < 0 || p.file >= len(p.files) {
		return
	}
	p.files[p.file].Patch = strings.ToValidUTF8(p.patch.String(), "\uFFFD")
	p.total += p.patch.Len()
	p.patch.Reset()
}

// finish returns the files; those the total limit kept out are truncated.
func (p *patchSplitter) finish() []FileDiff {
	p.closeFile()
	if p.spent {
		for i := p.file + 1; i < len(p.files); i++ {
			p.files[i].Truncated = true
		}
	}
	return p.files
}
