package codexhost

import (
	"context"
	"syscall"
	"testing"

	"github.com/blackpaw-studio/leo/internal/codexapp"
)

// probe is a second client that drives the fake app-server.
type probe struct {
	f    *fixture
	ctx  context.Context
	conn *codexapp.Conn
}

func newProbe(f *fixture) *probe {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	f.t.Cleanup(cancel)
	conn, err := codexapp.Dial(ctx, f.launch.Socket())
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = conn.Close() })
	return &probe{f: f, ctx: ctx, conn: conn}
}

func (p *probe) call(method string, params, out any) {
	p.f.t.Helper()
	if err := p.conn.Call(p.ctx, method, params, out); err != nil {
		p.f.t.Fatal(err)
	}
}

func (p *probe) announce(thread string) { p.call("fake/announce", fakeParams{ThreadID: thread}, nil) }

func (p *probe) status(thread, kind string, flags ...string) {
	p.call("fake/status", fakeParams{ThreadID: thread, Type: kind, Flags: flags}, nil)
}

// reconnect drops the wrapper's connection and waits for its next one.
func (p *probe) reconnect() {
	p.f.t.Helper()
	p.call("fake/drop", nil, nil)
	waitFor(p.f.t, "the wrapper to reconnect", func() bool {
		var res struct{ Others int }
		p.call("fake/clients", nil, &res)
		return res.Others > 0
	})
}

// settled returns once the wrapper has handled every notification sent so far:
// it then reads a thread that only this call mentions.
func (p *probe) settled(marker string) {
	p.f.t.Helper()
	p.status(marker, "active")
	waitFor(p.f.t, "the wrapper to read "+marker, func() bool {
		var res struct{ Count int }
		p.call("fake/reads", fakeParams{ThreadID: marker}, &res)
		return res.Count > 0
	})
}

func onThread(thread string, used bool) codexapp.Status {
	return codexapp.Status{Mode: codexapp.ModeAppServer, Thread: thread, Used: used}
}

// followingB leaves the wrapper on thread B with thread A in the given status.
func followingB(t *testing.T, statusOfA string) (*fixture, *probe) {
	t.Helper()
	f := newFixture(t)
	t.Setenv(announceEnv, "A")
	t.Setenv(tuiEnv, "hang")
	f.run()
	f.statusBecomes(onThread("A", false))
	p := newProbe(f)
	p.status("A", statusOfA)
	p.announce("B")
	f.statusBecomes(onThread("B", false))
	return f, p
}

func stopTUI(f *fixture) {
	f.t.Helper()
	if err := f.process("tui").Signal(syscall.SIGTERM); err != nil {
		f.t.Fatal(err)
	}
	f.result()
}

func TestOlderActiveThreadDoesNotTakeOverAfterARedial(t *testing.T) {
	tests := []struct {
		name   string
		refuse string // the baseline call that fails
	}{
		{name: "the loaded threads are read"},
		{name: "listing the loaded threads fails", refuse: "thread/loaded/list"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, p := followingB(t, "active")
			if tt.refuse != "" {
				p.call("fake/refuse", fakeParams{Method: tt.refuse}, nil)
			}
			p.reconnect()

			p.status("A", "active", "waitingOnApproval")
			p.settled("marker")

			if got := f.status(); got != onThread("B", false) {
				t.Errorf("status = %+v, want B", got)
			}
			stopTUI(f)
		})
	}
}

func TestResumeAfterARedialStillTakesOver(t *testing.T) {
	f, p := followingB(t, "idle")
	p.reconnect()
	// The new connection reads the loaded threads before it handles any
	// notification. A turning active during that would be found active rather
	// than seen to turn, so wait until it is done.
	p.settled("marker")

	p.status("A", "active")

	f.statusBecomes(onThread("A", true))
	stopTUI(f)
}

func TestAppServerStatusIsWrittenBeforeTheTUIStarts(t *testing.T) {
	f := newFixture(t, "resume", "thread-9")
	t.Setenv(tuiEnv, "exit:0")
	start := f.deps.Start
	atStart := make(chan codexapp.Status, 1)
	f.deps.Start = func(c Command) (Process, error) {
		if len(c.Args) > 0 && c.Args[0] != "app-server" {
			status, err := f.launch.ReadStatus()
			if err != nil {
				t.Errorf("no status when the TUI starts: %v", err)
			}
			atStart <- status
		}
		return start(c)
	}
	f.run()

	f.result()

	if got := receive(t, atStart, "the TUI"); got != onThread("thread-9", true) {
		t.Errorf("status at TUI start = %+v", got)
	}
}
