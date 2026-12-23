package cli

import (
	"os"

	"golang.org/x/sys/unix"
)

// flushStdinTTY discards input the terminal has queued but nothing has read.
func flushStdinTTY() error {
	return unix.IoctlSetInt(int(os.Stdin.Fd()), unix.TCFLSH, unix.TCIFLUSH) // #nosec G115 -- a file descriptor fits in an int
}
