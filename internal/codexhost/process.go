package codexhost

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
)

// Command is a child process to start. It inherits the environment.
type Command struct {
	Path string
	Args []string
	Dir  string // "" is the wrapper's
	// A nil file is /dev/null.
	Stdin, Stdout, Stderr *os.File
	// Detach puts the child in its own session, and so process group.
	Detach bool
}

// Process is a started child.
type Process interface {
	// Done is closed once the child has exited and been reaped.
	Done() <-chan struct{}
	// ExitCode is valid after Done: 128+signal when a signal ended it.
	ExitCode() int
	Signal(os.Signal) error
	// KillGroup SIGKILLs the group a detached child leads.
	KillGroup() error
}

type child struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func start(c Command) (Process, error) {
	cmd := exec.Command(c.Path, c.Args...) // #nosec G204 -- the codex binary and argv leo built
	cmd.Dir = c.Dir
	// Assigned only when set: a nil *os.File in an interface is not nil.
	if c.Stdin != nil {
		cmd.Stdin = c.Stdin
	}
	if c.Stdout != nil {
		cmd.Stdout = c.Stdout
	}
	if c.Stderr != nil {
		cmd.Stderr = c.Stderr
	}
	if c.Detach {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", c.Path, err)
	}
	p := &child{cmd: cmd, done: make(chan struct{})}
	go func() {
		// The status is read from ProcessState; a failed status is no error
		// here.
		_ = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

func (p *child) Done() <-chan struct{} { return p.done }

func (p *child) ExitCode() int {
	state := p.cmd.ProcessState
	if state == nil {
		return exitFailure
	}
	if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return exitSignalBase + int(ws.Signal())
	}
	return state.ExitCode()
}

func (p *child) Signal(sig os.Signal) error { return p.cmd.Process.Signal(sig) }

func (p *child) KillGroup() error {
	err := syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func notifySignals() (<-chan os.Signal, func()) {
	ch := make(chan os.Signal, 8)
	signal.Notify(ch, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGQUIT, syscall.SIGINT)
	return ch, func() { signal.Stop(ch) }
}

func execProcess(path string, argv []string) error {
	resolved, err := exec.LookPath(path)
	if err != nil {
		return err
	}
	return syscall.Exec(resolved, argv, os.Environ()) // #nosec G204 -- the codex binary and argv leo built
}

func tick(every time.Duration) (<-chan time.Time, func()) {
	t := time.NewTicker(every)
	return t.C, t.Stop
}

// DefaultDeps runs real processes on this process's terminal.
func DefaultDeps() Deps {
	return Deps{
		Start:   start,
		Signals: notifySignals,
		After:   time.After,
		Every:   tick,
		Exec:    execProcess,
		Stdin:   os.Stdin,
		Stdout:  os.Stdout,
		Stderr:  os.Stderr,
	}
}
