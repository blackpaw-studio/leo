package codexapp

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/blackpaw-studio/leo/internal/peercred"
)

// reaper holds what tests replace: the clock and the waits measured on it.
type reaper struct {
	lockWait time.Duration // for the wrapper to exit and release its lock
	exitWait time.Duration // for a killed server's socket to stop answering
	poll     time.Duration
	after    func(time.Duration) <-chan time.Time
}

func defaultReaper() reaper {
	return reaper{lockWait: 6 * time.Second, exitWait: 2 * time.Second, poll: 50 * time.Millisecond, after: time.After}
}

// Reap ends a launch and removes its files. Call it after the launch's tmux
// session is gone: it waits up to 6 s for the wrapper to release the lock,
// SIGKILLs whatever still answers on the socket, then unlinks.
//
// If the wrapper never released the lock the launch is still reaped, and the
// error wraps ErrLocked. If a server could not be killed, or ctx ended, the
// files stay.
func Reap(ctx context.Context, l Launch) error { return defaultReaper().reap(ctx, l) }

// Sweep reaps every launch in dir whose lock is free, leaving those with a
// live wrapper alone. A lone lock file is left too: it may be a wrapper that
// is about to lock it. A missing dir is not an error.
func Sweep(ctx context.Context, dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("codexapp: sweep: %w", err)
	}
	seen := map[string]bool{}
	var errs []error
	for _, e := range entries {
		id, ext, _ := strings.Cut(e.Name(), ".")
		l := Launch{Dir: dir, ID: id}
		if seen[id] || l.validate() != nil || ("."+ext != socketExt && "."+ext != statusExt) {
			continue
		}
		seen[id] = true
		if err := defaultReaper().sweepOne(ctx, l); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (r reaper) sweepOne(ctx context.Context, l Launch) error {
	lock, err := l.Lock()
	if errors.Is(err, ErrLocked) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	return r.destroy(ctx, l)
}

func (r reaper) reap(ctx context.Context, l Launch) error {
	if err := l.validate(); err != nil {
		return err
	}
	lock, lockErr := r.waitLock(ctx, l)
	switch {
	case errors.Is(lockErr, fs.ErrNotExist):
		return nil // no launch directory, so no launch
	case lockErr != nil && !errors.Is(lockErr, ErrLocked):
		return fmt.Errorf("codexapp: reap %s: %w", l.ID, lockErr)
	case lock != nil:
		defer func() { _ = lock.Close() }()
	}
	if err := r.destroy(ctx, l); err != nil {
		return errors.Join(err, lockErr)
	}
	if lockErr != nil {
		return fmt.Errorf("codexapp: reaped %s although the wrapper still held it after %s: %w", l.ID, r.lockWait, lockErr)
	}
	return nil
}

// waitLock polls for the lock until lockWait passes, returning ErrLocked then.
func (r reaper) waitLock(ctx context.Context, l Launch) (*Lock, error) {
	deadline := r.after(r.lockWait)
	for {
		lock, err := l.Lock()
		if !errors.Is(err, ErrLocked) {
			return lock, err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline:
			return nil, err
		case <-r.after(r.poll):
		}
	}
}

// destroy kills the launch's server, if one answers, then unlinks its files.
func (r reaper) destroy(ctx context.Context, l Launch) error {
	if err := r.killServer(ctx, l.Socket()); err != nil {
		return fmt.Errorf("codexapp: reap %s: %w", l.ID, err)
	}
	return l.unlink()
}

// killServer SIGKILLs the process the kernel names as the socket's peer, and
// returns once the socket has stopped answering.
func (r reaper) killServer(ctx context.Context, socket string) error {
	conn, err := dialSocket(ctx, socket)
	if conn == nil {
		return err
	}
	pid, err := peercred.PID(conn)
	_ = conn.Close()
	if err != nil {
		return fmt.Errorf("identify server on %s: %w", socket, err)
	}
	if pid <= 1 || pid == os.Getpid() {
		return fmt.Errorf("refusing to kill pid %d behind %s", pid, socket)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("kill server %d: %w", pid, err)
	}
	deadline := r.after(r.exitWait)
	for {
		conn, err := dialSocket(ctx, socket)
		if conn == nil {
			return err
		}
		_ = conn.Close()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline:
			return fmt.Errorf("server %d still answers on %s after SIGKILL", pid, socket)
		case <-r.after(r.poll):
		}
	}
}

// dialSocket returns a nil conn and nil error when nothing is listening.
func dialSocket(ctx context.Context, socket string) (net.Conn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", socket)
	switch {
	case err == nil:
		return conn, nil
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, syscall.ENOTSOCK):
		return nil, nil
	default:
		return nil, fmt.Errorf("probe %s: %w", socket, err)
	}
}
