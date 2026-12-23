package cli

import (
	"os"

	"golang.org/x/sys/unix"
)

// flushStdinTTY discards input the terminal has queued but nothing has read.
func flushStdinTTY() error {
	// TIOCFLUSH takes FREAD/FWRITE flags; FREAD shares TCIFLUSH's value.
	return unix.IoctlSetPointerInt(int(os.Stdin.Fd()), unix.TIOCFLUSH, unix.TCIFLUSH) // #nosec G115 -- a file descriptor fits in an int
}
