// Package turns records what changed in an agent's git workspace during each
// of its recent turns, and can undo and redo the newest of them.
//
// Everything is stored in the workspace repo's own refs, under
// refs/leo/turns/<agent>/<seq>. Snapshots are built in a private index, so the
// user's index, HEAD and commits never change. Git runs hardened: nothing the
// repository configures (hooks, filters, fsmonitor, diff drivers) executes.
package turns

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

const (
	// commandTimeout bounds one git command by default.
	commandTimeout = 5 * time.Second
	// cancelGrace is how long a cancelled git gets to remove its lock files
	// after SIGTERM before it is killed.
	cancelGrace = 100 * time.Millisecond
	// outputGrace is how long output may trail an exited git. It only runs out
	// when something still holds the pipe, or the host is badly overloaded.
	outputGrace = time.Second
)

// Cmd is one git invocation: Args are what follows `git`, Env is added to the
// hardened environment.
type Cmd struct {
	Dir   string
	Env   []string
	Stdin io.Reader
	Args  []string
	// Unhurried leaves the command only its ctx's deadline.
	Unhurried bool
}

// Runner runs git. Implementations harden every call; see ExecRunner.
type Runner interface {
	// Run returns the command's output and exit code. A non-zero exit is not
	// an error; a command that could not run or whose ctx ended is.
	Run(ctx context.Context, c Cmd) (stdout, stderr []byte, exit int, err error)
	// Stream hands stdout to read. When read returns before EOF the command
	// is stopped and its exit is ignored; otherwise a non-zero exit is an
	// error.
	Stream(ctx context.Context, c Cmd, read func(io.Reader) error) error
}

// hardenedArgs come before every subcommand.
var hardenedArgs = []string{
	"-c", "core.fsmonitor=false",
	"-c", "core.hooksPath=/dev/null", // update-ref runs reference-transaction
	"-c", "core.splitIndex=false",
	"-c", "core.safecrlf=false", // must not fail an add
	"-c", "core.logAllRefUpdates=false", // a reflog would pin pruned snapshots
	"-c", "i18n.commitEncoding=UTF-8",
	"-c", "advice.addEmbeddedRepo=false",
}

// hardenedEnv is the process environment without any inherited GIT_* variable
// (a hook's GIT_DIR or GIT_INDEX_FILE would redirect every command), plus the
// fixed identity snapshot commits carry.
func hardenedEnv(environ []string) []string {
	env := make([]string, 0, len(environ)+8)
	for _, kv := range environ {
		if !strings.HasPrefix(kv, "GIT_") && !strings.HasPrefix(kv, "LC_ALL=") {
			env = append(env, kv)
		}
	}
	return append(env,
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
		"GIT_AUTHOR_NAME=leo", "GIT_AUTHOR_EMAIL=bots@blackpaw.studio",
		"GIT_COMMITTER_NAME=leo", "GIT_COMMITTER_EMAIL=bots@blackpaw.studio",
	)
}

// ExecRunner runs the real git, hardened, never through a shell.
type ExecRunner struct {
	// Timeout bounds one command that isn't Unhurried; 0 means 5 seconds.
	Timeout time.Duration
}

func (e ExecRunner) bound(ctx context.Context, c Cmd) (context.Context, context.CancelFunc) {
	switch {
	case c.Unhurried:
		return context.WithCancel(ctx)
	case e.Timeout != 0:
		return context.WithTimeout(ctx, e.Timeout)
	}
	return context.WithTimeout(ctx, commandTimeout)
}

// unhurried runs every command with only its ctx's deadline.
type unhurried struct{ Runner }

func (u unhurried) Run(ctx context.Context, c Cmd) (stdout, stderr []byte, exit int, err error) {
	c.Unhurried = true
	return u.Runner.Run(ctx, c)
}

func (u unhurried) Stream(ctx context.Context, c Cmd, read func(io.Reader) error) error {
	c.Unhurried = true
	return u.Runner.Stream(ctx, c, read)
}

// command prepares git in its own process group, so that cancelling ctx also
// ends any filter process git started. Call release once it was waited for.
func (ExecRunner) command(ctx context.Context, c Cmd) (cmd *exec.Cmd, release func()) {
	args := append(append([]string{}, hardenedArgs...), c.Args...)
	cmd = exec.CommandContext(ctx, "git", args...) // #nosec G204 -- args are built by this package, never from a shell string
	cmd.Dir = c.Dir
	cmd.Env = append(hardenedEnv(os.Environ()), c.Env...)
	cmd.Stdin = c.Stdin
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	waited := make(chan struct{})
	cmd.Cancel = func() error {
		group := -cmd.Process.Pid
		go func() {
			select {
			case <-waited:
			case <-time.After(cancelGrace):
				_ = syscall.Kill(group, syscall.SIGKILL)
			}
		}()
		return syscall.Kill(group, syscall.SIGTERM)
	}
	cmd.WaitDelay = outputGrace
	return cmd, func() { close(waited) }
}

// Run implements Runner.
func (e ExecRunner) Run(ctx context.Context, c Cmd) ([]byte, []byte, int, error) {
	ctx, cancel := e.bound(ctx, c)
	defer cancel()
	cmd, release := e.command(ctx, c)
	defer release()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	exit, err := exitOf(ctx, c, err)
	return stdout.Bytes(), stderr.Bytes(), exit, err
}

// Stream implements Runner.
func (e ExecRunner) Stream(ctx context.Context, c Cmd, read func(io.Reader) error) error {
	ctx, cancel := e.bound(ctx, c)
	defer cancel()
	cmd, release := e.command(ctx, c)
	defer release()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("git %s: %w", c.Args[0], err)
	}
	out := &eofReader{r: stdout}
	readErr := read(out)
	timedOut := ctx.Err()
	if !out.eof {
		cancel()
	}
	exit, waitErr := exitOf(ctx, c, cmd.Wait())
	switch {
	case timedOut != nil:
		return fmt.Errorf("git %s: %w", c.Args[0], timedOut)
	case readErr != nil:
		return readErr
	case !out.eof:
		return nil
	case waitErr != nil:
		return waitErr
	case exit != 0:
		return exitError(c.Args[0], exit, stderr.Bytes())
	}
	return nil
}

// eofReader notes whether its reader was drained.
type eofReader struct {
	r   io.Reader
	eof bool
}

func (e *eofReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if errors.Is(err, io.EOF) {
		e.eof = true
	}
	return n, err
}

// exitOf separates a command that ran and exited non-zero from one that could
// not run or was cut off by ctx.
func exitOf(ctx context.Context, c Cmd, err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	if ctx.Err() != nil {
		return 0, fmt.Errorf("git %s: %w", c.Args[0], ctx.Err())
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.Exited() {
		return exitErr.ExitCode(), nil
	}
	return 0, fmt.Errorf("git %s: %w", c.Args[0], err)
}

// maxErrorOutput bounds the stderr kept in an error.
const maxErrorOutput = 500

func exitError(subcommand string, exit int, stderr []byte) error {
	msg := strings.TrimSpace(string(stderr))
	if len(msg) > maxErrorOutput {
		msg = msg[:maxErrorOutput]
	}
	return fmt.Errorf("git %s: exit %d: %s", subcommand, exit, strings.ToValidUTF8(msg, ""))
}
