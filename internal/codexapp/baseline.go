package codexapp

import (
	"context"
	"errors"
	"fmt"
)

const (
	methodThreadLoaded = "thread/loaded/list"
	loadedPages        = 20
)

// Baseline records the threads the server has loaded as already known, letting
// none take over. Use it on a connection that joins a server already in use,
// where an older thread may be mid-turn and its next status report would
// otherwise look like it turning active. Call it before the first Handle: with
// a Conn, before OnNotify.
//
// A thread found idle still takes over when it turns active, as does one that
// starts later. On error, the current thread is kept when an unrecorded thread
// reports being active, until it is seen idle and then active.
func (t *Tracker) Baseline(ctx context.Context) error {
	if err := t.recordLoaded(ctx); err != nil {
		t.confirm = func(string) bool { return false }
		return fmt.Errorf("codexapp: baseline: %w", err)
	}
	return nil
}

func (t *Tracker) recordLoaded(ctx context.Context) error {
	params := map[string]any{}
	var failures []error
	for range loadedPages {
		var page struct {
			Data       []string `json:"data"`
			NextCursor string   `json:"nextCursor"`
		}
		if err := t.caller.Call(ctx, methodThreadLoaded, params, &page); err != nil {
			return errors.Join(append(failures, err)...)
		}
		for _, id := range page.Data {
			thread, err := t.read(ctx, id)
			if err != nil {
				failures = append(failures, fmt.Errorf("thread %s: %w", id, err))
				continue
			}
			t.update(func(f Follower) Follower { return f.recorded(thread) })
		}
		if page.NextCursor == "" {
			return errors.Join(failures...)
		}
		params = map[string]any{"cursor": page.NextCursor}
	}
	return errors.Join(append(failures, fmt.Errorf("more than %d pages of loaded threads", loadedPages))...)
}
