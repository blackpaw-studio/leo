package codexhost

import (
	"context"
	"fmt"

	"github.com/blackpaw-studio/leo/internal/codexapp"
)

// The server's output goes to the launch's log: on the pane it would be drawn
// over the TUI. So does the wrapper's while the TUI is on screen.

// openLog starts the launch's server log and keeps it bounded until the
// returned func is called. Without one the server's output is discarded.
func (h *host) openLog(launch codexapp.Launch) (stop func()) {
	log, err := launch.OpenLog()
	if err != nil {
		h.logf("discarding the app-server's output: %v", err)
		return func() {}
	}
	h.log = log
	if err := launch.PruneLogs(); err != nil {
		h.logf("%v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	ticks, stopTicks := h.deps.Every(logCheckEvery)
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticks:
				if err := codexapp.TrimLog(log, maxServerLog); err != nil {
					h.logf("%v", err)
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
		stopTicks()
		_ = log.Close()
	}
}

// naming is err with where to read what the server had to say.
func (h *host) naming(err error) string {
	if h.log == nil {
		return err.Error()
	}
	return fmt.Sprintf("%v (app-server log: %s)", err, h.log.Name())
}

func (h *host) logf(format string, args ...any) {
	line := fmt.Sprintf("leo codex-host: "+format+"\n", args...)
	if h.log != nil {
		_, _ = h.log.WriteString(line)
	}
	if !h.tuiOnScreen.Load() {
		_, _ = h.deps.Stderr.WriteString(line)
	}
}
