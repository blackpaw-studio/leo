package tmux

import (
	"context"
	"fmt"
)

// CapturePane returns the visible text of session's active pane.
func CapturePane(ctx context.Context, tmuxPath, session string) (string, error) {
	out, err := execCommand(ctx, tmuxPath, Args("capture-pane", "-p", "-t", PaneTarget(session))...).Output()
	if err != nil {
		return "", fmt.Errorf("tmux capture-pane %s: %w", session, err)
	}
	return string(out), nil
}
