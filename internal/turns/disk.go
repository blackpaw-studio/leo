package turns

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"
)

// disk looks at the work tree by exact name. On a case-insensitive filesystem
// a path "exists" under any casing, and taking a.txt for A.txt there would
// overwrite or remove the wrong file. It reads through os.Root, so nothing
// outside the work tree is reached, and caches listings: use one per look.
type disk struct {
	root     *os.Root
	listings map[string]map[string]fs.DirEntry
}

func newDisk(root *os.Root) *disk {
	return &disk{root: root, listings: map[string]map[string]fs.DirEntry{}}
}

// presence is what the work tree holds at one path.
type presence struct {
	kind presenceKind
	// at is the path on disk that kind speaks of: the path itself, a casing
	// of it, or the ancestor in its way.
	at string
}

type presenceKind int

const (
	// absent: nothing there, and nothing in the way.
	absent presenceKind = iota
	// aFile: a regular file or symlink.
	aFile
	// aDir: a directory.
	aDir
	// blocked: something else is there under this name: a file or symlink
	// where an ancestor directory would be, or a file named in another case.
	blocked
	// foreign: inside a nested repository, or a special file. Not to be
	// touched.
	foreign
)

func (d *disk) list(dir string) (map[string]fs.DirEntry, error) {
	if l, ok := d.listings[dir]; ok {
		return l, nil
	}
	f, err := d.root.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("listing %q: %w", dir, err)
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, fmt.Errorf("listing %q: %w", dir, err)
	}
	l := make(map[string]fs.DirEntry, len(entries))
	for _, e := range entries {
		l[e.Name()] = e
	}
	d.listings[dir] = l
	return l, nil
}

// find is the entry at name in dir and the name it has on disk; nil when there
// is none.
func (d *disk) find(dir, name string) (entry fs.DirEntry, actual string, err error) {
	l, err := d.list(dir)
	if err != nil {
		return nil, "", err
	}
	if e, ok := l[name]; ok {
		return e, name, nil
	}
	fi, err := d.root.Lstat(path.Join(dir, name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("looking at %q: %w", path.Join(dir, name), err)
	}
	for other, e := range l {
		if strings.EqualFold(other, name) {
			return e, other, nil
		}
	}
	// The filesystem stores the name in another Unicode form.
	return fs.FileInfoToDirEntry(fi), name, nil
}

// look says what is at p.
func (d *disk) look(p string) (presence, error) {
	dir, exact := ".", true
	parts := strings.Split(p, "/")
	for i, name := range parts {
		e, actual, err := d.find(dir, name)
		if err != nil {
			return presence{}, err
		}
		if e == nil {
			return presence{kind: absent}, nil
		}
		exact = exact && actual == name
		at := path.Join(dir, actual)
		last := i == len(parts)-1
		switch {
		case !last && e.IsDir():
			if inside, _, err := d.find(at, ".git"); err != nil {
				return presence{}, err
			} else if inside != nil {
				return presence{kind: foreign, at: at}, nil
			}
			dir = at
		case e.IsDir():
			return presence{kind: aDir, at: at}, nil
		case e.Type() != 0 && e.Type() != fs.ModeSymlink:
			return presence{kind: foreign, at: at}, nil
		case !last || !exact:
			return presence{kind: blocked, at: at}, nil
		default:
			return presence{kind: aFile, at: at}, nil
		}
	}
	return presence{kind: absent}, nil
}

var errOutside = errors.New("holds other files")

// onlyHolds reports whether every file under dir is in allowed.
func (d *disk) onlyHolds(dir string, allowed map[string]bool) (bool, error) {
	err := fs.WalkDir(d.root.FS(), dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !e.IsDir() && !allowed[p] {
			return errOutside
		}
		return nil
	})
	if errors.Is(err, errOutside) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("looking through %q: %w", dir, err)
	}
	return true, nil
}

// entry is a path's mode and blob in some tree; the zero entry is none.
type entry struct{ mode, id string }

// diskEntries reads the given files as `git add` would, whatever the ignore
// rules or the user's index say about them. Callers hold a quarantine.
func (r *repo) diskEntries(ctx context.Context, paths []string) (map[string]entry, error) {
	entries := map[string]entry{}
	if len(paths) == 0 {
		return entries, nil
	}
	err := withTempIndex(func(index string) error {
		if _, err := r.gitEnv(ctx, indexEnv(index), nulList(paths), "update-index", "-z", "--add", "--stdin"); err != nil {
			return err
		}
		staged, err := r.indexEntries(ctx, indexEnv(index))
		for _, s := range staged {
			entries[s.path] = s.entry
		}
		return err
	})
	return entries, err
}

type indexEntry struct {
	entry
	path     string
	unmerged bool
}

// indexEntries lists the index env names, by default the user's.
func (r *repo) indexEntries(ctx context.Context, env []string) ([]indexEntry, error) {
	out, err := r.gitEnv(ctx, env, nil, "ls-files", "-s", "-z")
	if err != nil {
		return nil, err
	}
	var entries []indexEntry
	for _, field := range nulFields(out) { // "<mode> <id> <stage>\t<path>"
		head, p, _ := strings.Cut(field, "\t")
		parts := strings.Fields(head)
		if len(parts) != 3 {
			return nil, fmt.Errorf("unexpected git ls-files output %q", head)
		}
		entries = append(entries, indexEntry{entry: entry{mode: parts[0], id: parts[1]}, path: p, unmerged: parts[2] != "0"})
	}
	return entries, nil
}

func nulList(paths []string) *strings.Reader {
	return strings.NewReader(strings.Join(paths, "\x00") + "\x00")
}
