//go:build !darwin && !linux

package cli

// flushStdinTTY is a no-op where leo has no terminal flush.
func flushStdinTTY() error { return nil }
