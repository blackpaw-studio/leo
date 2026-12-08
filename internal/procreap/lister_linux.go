//go:build linux

package procreap

import (
	"fmt"
	"os"
	"strconv"
)

type procLister struct{ root string }

func newLister() Lister { return procLister{root: "/proc"} }

// List reads /proc/<pid>/exe for every numeric entry. Entries that vanish or
// cannot be read (another user's process, a kernel thread) are skipped.
func (l procLister) List() ([]Proc, error) {
	entries, err := os.ReadDir(l.root)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", l.root, err)
	}
	procs := make([]Proc, 0, len(entries))
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		exe, err := os.Readlink(fmt.Sprintf("%s/%d/exe", l.root, pid))
		if err != nil {
			continue
		}
		procs = append(procs, Proc{PID: pid, Exe: exe})
	}
	return procs, nil
}
