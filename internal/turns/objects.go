package turns

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// quarantineName starts the name of a quarantine's directory. git's own have
// the same prefix, so `git gc` removes one that a crash left behind.
const quarantineName = "tmp_objdir-leo-"

// quarantine makes git write new objects to a private directory until
// keepObjects or release, whichever comes first. A git that is killed leaves
// its half-written object behind, as big as the file it was adding, and an
// operation that stops midway leaves whole ones; release deletes them all. It
// does nothing while a quarantine is active.
func (r *repo) quarantine(ctx context.Context) (release func(), err error) {
	if r.objects != "" {
		return func() {}, nil
	}
	out, err := r.git(ctx, nil, "rev-parse", "--git-path", "objects")
	if err != nil {
		return nil, err
	}
	store := strings.TrimSuffix(string(out), "\n")
	if !filepath.IsAbs(store) {
		store = filepath.Join(r.root, store)
	}
	// Inside the store, so that keeping an object is a rename.
	dir, err := os.MkdirTemp(store, quarantineName)
	if err != nil {
		return nil, fmt.Errorf("creating object quarantine: %w", err)
	}
	r.store, r.objects = store, dir
	return func() {
		r.objects = ""
		if err := os.RemoveAll(dir); err != nil {
			r.logf("turns: removing object quarantine: %v", err)
		}
	}, nil
}

// objectsEnv points git at the active quarantine, if any.
func (r *repo) objectsEnv() []string {
	if r.objects == "" {
		return nil
	}
	// The list is colon-separated; git reads a quoted entry C-style.
	store := `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(r.store) + `"`
	return []string{"GIT_OBJECT_DIRECTORY=" + r.objects, "GIT_ALTERNATE_OBJECT_DIRECTORIES=" + store}
}

// keepObjects moves the quarantined objects into the repository's store and
// ends the quarantine. Refs to them may only be written afterwards.
func (r *repo) keepObjects() error {
	if r.objects == "" {
		return nil
	}
	dirs, err := os.ReadDir(r.objects)
	if err != nil {
		return fmt.Errorf("keeping objects: %w", err)
	}
	for _, d := range dirs { // "pack", and one per first byte of an object id
		if !d.IsDir() || (d.Name() != "pack" && len(d.Name()) != 2) {
			continue
		}
		if err := moveObjects(filepath.Join(r.objects, d.Name()), filepath.Join(r.store, d.Name())); err != nil {
			return fmt.Errorf("keeping objects: %w", err)
		}
	}
	r.objects = ""
	return nil
}

// moveObjects moves the files of from into to. Objects and packs are named by
// their content, so one that already exists there is the same.
func moveObjects(from, to string) error {
	if _, err := os.Lstat(to); errors.Is(err, fs.ErrNotExist) {
		if os.Rename(from, to) == nil { // keeps the permissions git chose
			return nil
		}
	}
	files, err := os.ReadDir(from)
	if err != nil {
		return err
	}
	// git takes a pack for complete once it sees the .idx.
	slices.SortStableFunc(files, func(a, b fs.DirEntry) int {
		return cmp.Compare(indexRank(a.Name()), indexRank(b.Name()))
	})
	for _, f := range files {
		if strings.HasPrefix(f.Name(), "tmp_") {
			continue
		}
		dst := filepath.Join(to, f.Name())
		if _, err := os.Lstat(dst); err == nil {
			continue
		}
		if err := os.Rename(filepath.Join(from, f.Name()), dst); err != nil {
			return err
		}
	}
	return nil
}

func indexRank(name string) int {
	if strings.HasSuffix(name, ".idx") {
		return 1
	}
	return 0
}
