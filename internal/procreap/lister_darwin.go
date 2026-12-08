//go:build darwin

package procreap

import (
	"fmt"
	"unsafe"

	"github.com/ebitengine/purego"
)

const (
	// procPidPathMax is PROC_PIDPATHINFO_MAXSIZE (4 * MAXPATHLEN).
	procPidPathMax = 4096
	// listHeadroom absorbs processes spawned between sizing the pid list and
	// filling it.
	listHeadroom = 64
)

// darwinLister lists processes through libproc, bound at first use.
type darwinLister struct {
	listAllPids func(buf unsafe.Pointer, size int32) int32
	pidPath     func(pid int32, buf unsafe.Pointer, size uint32) int32
	err         error
}

func newLister() Lister {
	l := &darwinLister{}
	l.err = l.bind()
	return l
}

// bind resolves the libSystem symbols with Dlsym before RegisterFunc, so a
// missing symbol is an error rather than a panic.
func (l *darwinLister) bind() error {
	lib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return fmt.Errorf("dlopen libSystem: %w", err)
	}
	listAddr, err := purego.Dlsym(lib, "proc_listallpids")
	if err != nil {
		return fmt.Errorf("dlsym proc_listallpids: %w", err)
	}
	pathAddr, err := purego.Dlsym(lib, "proc_pidpath")
	if err != nil {
		return fmt.Errorf("dlsym proc_pidpath: %w", err)
	}
	purego.RegisterFunc(&l.listAllPids, listAddr)
	purego.RegisterFunc(&l.pidPath, pathAddr)
	return nil
}

// List returns every process whose executable path libproc can read.
// Processes owned by others or exiting mid-scan are skipped.
func (l *darwinLister) List() ([]Proc, error) {
	if l.err != nil {
		return nil, l.err
	}
	pids, err := l.pids()
	if err != nil {
		return nil, err
	}
	path := make([]byte, procPidPathMax)
	procs := make([]Proc, 0, len(pids))
	for _, pid := range pids {
		n := l.pidPath(pid, unsafe.Pointer(&path[0]), procPidPathMax)
		if n <= 0 {
			continue
		}
		procs = append(procs, Proc{PID: int(pid), Exe: string(path[:n])})
	}
	return procs, nil
}

// pids sizes the pid list with proc_listallpids(NULL, 0), then fills a
// buffer with headroom.
func (l *darwinLister) pids() ([]int32, error) {
	count := l.listAllPids(nil, 0)
	if count <= 0 {
		return nil, fmt.Errorf("proc_listallpids sizing returned %d", count)
	}
	buf := make([]int32, int(count)+listHeadroom)
	n := l.listAllPids(unsafe.Pointer(&buf[0]), int32(len(buf))*int32(unsafe.Sizeof(buf[0])))
	if n <= 0 {
		return nil, fmt.Errorf("proc_listallpids returned %d", n)
	}
	return buf[:min(int(n), len(buf))], nil
}
