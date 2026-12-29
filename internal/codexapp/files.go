package codexapp

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

// MaxSocketPath is the longest unix socket path leo uses: macOS's sun_path
// holds 104 bytes including the terminating NUL.
const MaxSocketPath = 103

const (
	launchIDBytes = 8 // 16 hex characters
	socketExt     = ".sock"
	statusExt     = ".json"
	lockExt       = ".lock"
	lockAttempts  = 3
)

var (
	// ErrSocketPathTooLong means the launch directory is too deep for a unix
	// socket; the agent has to run without an app-server.
	ErrSocketPathTooLong = errors.New("codexapp: socket path too long")
	// ErrLocked means a live wrapper (or another reaper) holds the launch.
	ErrLocked = errors.New("codexapp: launch is locked")

	launchIDPattern = regexp.MustCompile(`^[0-9a-f]{16}$`)
)

// Launch names the files of one app-server launch, all in Dir and all sharing
// the ID stem: the socket, the status file and the lock.
type Launch struct {
	Dir string
	ID  string
}

// NewLaunch picks a fresh launch in dir, creating dir if needed and making it
// private (0700). It creates no launch files: the wrapper does, after Lock.
func NewLaunch(dir string) (Launch, error) {
	var raw [launchIDBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return Launch{}, fmt.Errorf("codexapp: launch id: %w", err)
	}
	l := Launch{Dir: filepath.Clean(dir), ID: hex.EncodeToString(raw[:])}
	if n := len(l.Socket()); n > MaxSocketPath {
		return Launch{}, fmt.Errorf("%w: %s is %d bytes, limit %d", ErrSocketPathTooLong, l.Socket(), n, MaxSocketPath)
	}
	if err := os.MkdirAll(l.Dir, 0o700); err != nil {
		return Launch{}, fmt.Errorf("codexapp: launch dir: %w", err)
	}
	if err := os.Chmod(l.Dir, 0o700); err != nil { // #nosec G302 -- a directory needs the owner execute bit
		return Launch{}, fmt.Errorf("codexapp: launch dir: %w", err)
	}
	return l, nil
}

// LaunchFromSocket recovers the launch a socket path belongs to. It fails
// unless the path is a launch socket directly inside dir.
func LaunchFromSocket(dir, socket string) (Launch, error) {
	id, isSocket := strings.CutSuffix(filepath.Base(socket), socketExt)
	l := Launch{Dir: filepath.Clean(dir), ID: id}
	if !isSocket || l.validate() != nil || l.Socket() != socket {
		return Launch{}, fmt.Errorf("codexapp: %q is not a launch socket in %s", socket, dir)
	}
	return l, nil
}

// Socket is the app-server's unix socket.
func (l Launch) Socket() string { return l.path(socketExt) }

// StatusPath is the file the wrapper records Status in.
func (l Launch) StatusPath() string { return l.path(statusExt) }

// LockPath is the file the wrapper holds locked for its lifetime.
func (l Launch) LockPath() string { return l.path(lockExt) }

func (l Launch) path(ext string) string { return filepath.Join(l.Dir, l.ID+ext) }

func (l Launch) validate() error {
	if l.Dir == "" || !launchIDPattern.MatchString(l.ID) {
		return fmt.Errorf("codexapp: invalid launch %q in %q", l.ID, l.Dir)
	}
	return nil
}

// Lock is a held launch lock.
type Lock struct{ file *os.File }

// Close releases the lock.
func (k *Lock) Close() error { return k.file.Close() }

// Lock takes the launch's flock without waiting; ErrLocked if it is held. The
// descriptor is close-on-exec, so the lock ends with this process (or its
// exec) and is not inherited by the server or TUI.
func (l Launch) Lock() (*Lock, error) {
	if err := l.validate(); err != nil {
		return nil, err
	}
	for range lockAttempts {
		f, err := os.OpenFile(l.LockPath(), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, fmt.Errorf("codexapp: lock: %w", err)
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { // #nosec G115 -- a descriptor fits in an int
			_ = f.Close()
			if errors.Is(err, syscall.EWOULDBLOCK) {
				return nil, fmt.Errorf("%w: %s", ErrLocked, l.ID)
			}
			return nil, fmt.Errorf("codexapp: flock %s: %w", l.LockPath(), err)
		}
		// A reaper may have unlinked the file between open and flock, which
		// would leave this a lock nobody else can see.
		if stillLinked(f, l.LockPath()) {
			return &Lock{file: f}, nil
		}
		_ = f.Close()
	}
	return nil, fmt.Errorf("codexapp: lock %s: file kept being replaced", l.LockPath())
}

// lockHeld reports whether the launch's wrapper (or a reaper) holds the lock,
// without creating the lock file.
func (l Launch) lockHeld() (bool, error) {
	f, err := os.Open(l.LockPath())
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("codexapp: lock: %w", err)
	}
	defer func() { _ = f.Close() }()                                  // releases the shared lock
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) // #nosec G115 -- a descriptor fits in an int
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("codexapp: flock %s: %w", l.LockPath(), err)
	}
	return false, nil
}

func stillLinked(f *os.File, path string) bool {
	held, err := f.Stat()
	if err != nil {
		return false
	}
	onDisk, err := os.Stat(path)
	return err == nil && os.SameFile(held, onDisk)
}

// Mode is how a launch ended up running codex.
type Mode string

const (
	// ModeAppServer is the TUI attached to this launch's app-server.
	ModeAppServer Mode = "app-server"
	// ModeDirect is codex run without one; Status.Reason says why.
	ModeDirect Mode = "direct"
)

// Status is what the wrapper records about its launch.
type Status struct {
	Mode   Mode   `json:"mode"`
	Reason string `json:"reason,omitempty"`
	// Thread is the thread on screen, and Used whether it has had a turn (only
	// then can it be resumed).
	Thread string `json:"thread,omitempty"`
	Used   bool   `json:"used,omitempty"`
}

// WriteStatus replaces the status file atomically.
func (l Launch) WriteStatus(s Status) (err error) {
	if err := l.validate(); err != nil {
		return err
	}
	data, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("codexapp: status: %w", err)
	}
	tmp, err := os.CreateTemp(l.Dir, l.ID+statusExt+".tmp-*")
	if err != nil {
		return fmt.Errorf("codexapp: status: %w", err)
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp.Name())
		}
	}()
	_, writeErr := tmp.Write(data)
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		return fmt.Errorf("codexapp: status: %w", err)
	}
	if err := os.Rename(tmp.Name(), l.StatusPath()); err != nil {
		return fmt.Errorf("codexapp: status: %w", err)
	}
	return nil
}

// ReadStatus reads the status file. The error wraps fs.ErrNotExist when the
// wrapper has not written one.
func (l Launch) ReadStatus() (Status, error) {
	if err := l.validate(); err != nil {
		return Status{}, err
	}
	data, err := os.ReadFile(l.StatusPath())
	if err != nil {
		return Status{}, fmt.Errorf("codexapp: status: %w", err)
	}
	var s Status
	if err := json.Unmarshal(data, &s); err != nil {
		return Status{}, fmt.Errorf("codexapp: status %s: %w", l.StatusPath(), err)
	}
	return s, nil
}

// unlink removes every file of the launch, the lock last.
func (l Launch) unlink() error {
	entries, err := os.ReadDir(l.Dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("codexapp: unlink %s: %w", l.ID, err)
	}
	var errs []error
	remove := func(path string) {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("codexapp: unlink: %w", err))
		}
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), l.ID+".") && e.Name() != l.ID+lockExt {
			remove(filepath.Join(l.Dir, e.Name()))
		}
	}
	remove(l.LockPath())
	return errors.Join(errs...)
}
