package service

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/blackpaw-studio/leo/internal/codexapp"
	"github.com/blackpaw-studio/leo/internal/harness"
)

// startCodex is the driver's Start for an agent behind an app-server: it gives
// the thread h's opening prompt, if one is due. A launch that turns out to run
// codex directly gets the driver's own Start, as does an opening the
// app-server certainly did not take. An opening whose launch ended first goes
// to the next launch.
func (s *Supervisor) startCodex(ctx context.Context, id *procIdentity, drv harness.SessionDriver, h harness.SessionHandle) error {
	for {
		run, err := id.codex.await(ctx)
		if errors.Is(err, errCodexDirect) {
			return drv.Start(ctx, h)
		}
		if err != nil {
			return nil // the agent stopped first
		}
		mode, err := run.session.Settled(ctx)
		switch {
		case err == nil && mode == codexapp.ModeDirect:
			return drv.Start(ctx, h)
		case err == nil:
			err = s.sendCodexOpening(ctx, run, h)
		}
		switch {
		case err == nil || ctx.Err() != nil:
			return nil
		case errors.Is(err, codexapp.ErrSessionClosed) && !errors.Is(err, codexapp.ErrDeliveryUnknown):
			if h.OpeningPrompt == "" {
				return nil // the next launch has its own start
			}
		case errors.Is(err, codexapp.ErrNotSent):
			fmt.Fprintf(os.Stderr, "[%s] the app-server did not take the opening prompt, pasting it: %v\n", id.Name(), err)
			h.SessionIDTracked = true
			return drv.Start(ctx, h)
		default:
			return fmt.Errorf("opening prompt may not have arrived: %w", err)
		}
	}
}

// sendCodexOpening sends h's opening unless the agent has a conversation
// already.
func (s *Supervisor) sendCodexOpening(ctx context.Context, run *codexRun, h harness.SessionHandle) error {
	if h.OpeningPrompt == "" || h.IDs.Get() != "" || run.session.Current().Used {
		return nil
	}
	return run.session.Send(ctx, "opening-"+run.launch.ID, h.OpeningPrompt)
}
