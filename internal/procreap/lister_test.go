//go:build darwin || linux

package procreap

import (
	"os"
	"path/filepath"
	"testing"
)

func TestListIncludesThisProcess(t *testing.T) {
	procs, err := newLister().List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if resolved, err := filepath.EvalSymlinks(self); err == nil {
		self = resolved
	}
	for _, p := range procs {
		if p.PID != os.Getpid() {
			continue
		}
		got := p.Exe
		if resolved, err := filepath.EvalSymlinks(got); err == nil {
			got = resolved
		}
		if got != self {
			t.Fatalf("exe of own pid = %q, want %q", got, self)
		}
		return
	}
	t.Fatalf("own pid %d not among %d listed processes", os.Getpid(), len(procs))
}
