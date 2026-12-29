package codexhost

import (
	"context"
	"encoding/json"
	"time"

	"github.com/blackpaw-studio/leo/internal/codexapp"
)

const (
	reconnectMin = 100 * time.Millisecond
	reconnectMax = 5 * time.Second
)

// resumedThread is the thread a launch opens on without announcing it, or the
// zero Current. A fork gets a new id, which the server does announce.
func resumedThread(tuiArgs []string) codexapp.Current {
	if len(tuiArgs) == 2 && tuiArgs[0] == "resume" {
		return codexapp.Current{Thread: tuiArgs[1], Used: true}
	}
	return codexapp.Current{}
}

func appServerStatus(current codexapp.Current) codexapp.Status {
	return codexapp.Status{Mode: codexapp.ModeAppServer, Thread: current.Thread, Used: current.Used}
}

// follow records the thread on screen in launch's status, reconnecting as
// needed, until the returned func is called. It takes ownership of conn, and
// nothing is written after that func returns.
func (h *host) follow(conn *codexapp.Conn, launch codexapp.Launch, seed codexapp.Current) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		current, rejoined := seed, false
		for ; conn != nil; conn, rejoined = h.redial(ctx), true {
			current = h.track(ctx, conn, launch, current, rejoined)
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// track follows one connection until it drops or ctx ends, closes it, and
// returns the thread then on screen. rejoined says an earlier connection was
// lost, so the server's threads may be mid-turn.
func (h *host) track(ctx context.Context, conn *codexapp.Conn, launch codexapp.Launch, seed codexapp.Current, rejoined bool) codexapp.Current {
	tracker := codexapp.NewTracker(conn, seed, func(current codexapp.Current) {
		if err := launch.WriteStatus(appServerStatus(current)); err != nil {
			h.logf("%v", err)
		}
	})
	// Before OnNotify, so the backlog is replayed against what is known.
	if rejoined {
		if err := tracker.Baseline(ctx); err != nil {
			h.logf("%v", err)
		}
	}
	conn.OnNotify(func(method string, raw json.RawMessage) {
		if err := tracker.Handle(ctx, method, raw); err != nil {
			h.logf("%v", err)
		}
	})
	select {
	case <-ctx.Done():
	case <-conn.Done():
	}
	_ = conn.Close()
	return tracker.Current()
}

// redial returns a new connection, or nil when ctx ends first.
func (h *host) redial(ctx context.Context) *codexapp.Conn {
	for delay := reconnectMin; ; delay = min(2*delay, reconnectMax) {
		select {
		case <-ctx.Done():
			return nil
		case <-h.deps.After(delay):
		}
		if conn, err := codexapp.Dial(ctx, h.spec.Socket); err == nil {
			return conn
		}
	}
}
