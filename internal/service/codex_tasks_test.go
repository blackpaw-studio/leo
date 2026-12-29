package service

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/blackpaw-studio/leo/internal/codexapp"
	"github.com/blackpaw-studio/leo/internal/codexapp/apptest"
	"github.com/blackpaw-studio/leo/internal/harness"
)

const testTaskPrompt = "run the nightly report"

type taskOutcome struct {
	res *harness.Result
	err error
}

// codexTask runs one persistent task against the fixture's agent.
type codexTask struct {
	ctx    context.Context
	cancel context.CancelFunc
	pasted chan string
	done   chan taskOutcome
}

func (f *codexFixture) runTask() *codexTask {
	f.t.Helper()
	ctx, cancel := context.WithCancel(testCtx(f.t))
	task := &codexTask{ctx: ctx, cancel: cancel, pasted: make(chan string, 4), done: make(chan taskOutcome, 1)}
	inject := f.sv.codexTaskInjector(taskInjector(nil, nil, 0, func(_ context.Context, session, prompt string) error {
		task.pasted <- session + "|" + prompt
		return nil
	}, nil))
	go func() {
		res, err := inject(ctx, "leo-"+codexTestAgent, testTaskPrompt)
		task.done <- taskOutcome{res, err}
	}()
	return task
}

// serveTurn has the app-server list one turn, starting with first (another
// message, or "" when the task opened it) and holding the task's message. It
// returns a func that ends the turn, and a channel that hears of every read.
func (f *codexFixture) serveTurn(w *fakeWrapper, taskID, first string) (finish func(codexapp.TurnStatus), reads <-chan codexapp.TurnStatus) {
	var mu sync.Mutex
	status := codexapp.TurnInProgress
	read := make(chan codexapp.TurnStatus, 64)
	items := []codexapp.Item{{Type: codexapp.ItemUserMessage, ClientID: taskID}, {Type: codexapp.ItemAgentMessage, Text: "the report"}}
	if first != "" {
		items = append([]codexapp.Item{{Type: codexapp.ItemUserMessage, ClientID: first}}, items...)
	}
	w.srv.Handle("thread/turns/list", func(c apptest.Call) {
		mu.Lock()
		now := status
		mu.Unlock()
		c.Reply(map[string]any{"data": []codexapp.Turn{{ID: "turn-1", Status: now, Items: items}}})
		read <- now
	})
	peer := w.srv.Accept()
	return func(end codexapp.TurnStatus) {
		mu.Lock()
		status = end
		mu.Unlock()
		peer.Notify("turn/completed", map[string]any{"threadId": "t-1"})
	}, read
}

func TestCodexTaskThatOpensItsTurnIsLeftToTheHooks(t *testing.T) {
	f := newCodexFixture(t, true, "")
	w := f.adopted(usedThread("t-1"))
	sent := w.sends(accept)
	task := f.runTask()
	msg := receive(t, sent, "the task")
	if msg.text != testTaskPrompt || !strings.HasPrefix(msg.id, "task-") {
		t.Errorf("sent %+v", msg)
	}
	f.serveTurn(w, msg.id, "")
	if got := receive(t, task.done, "the injector"); got.res != nil || got.err != nil {
		t.Errorf("injector = %+v, %v; want nil, nil while the turn runs", got.res, got.err)
	}
	none(t, task.pasted, "pasted")
}

func TestCodexTaskThatSteersATurnReturnsItsResult(t *testing.T) {
	for _, tc := range []struct {
		status  codexapp.TurnStatus
		text    string
		failure string
	}{
		{codexapp.TurnCompleted, "the report", ""},
		{codexapp.TurnInterrupted, "", "interrupted"},
		{codexapp.TurnFailed, "", "turn failed"},
	} {
		t.Run(string(tc.status), func(t *testing.T) {
			f := newCodexFixture(t, true, "")
			w := f.adopted(usedThread("t-1"))
			sent := w.sends(accept)
			task := f.runTask()
			msg := receive(t, sent, "the task")
			finish, reads := f.serveTurn(w, msg.id, "typed")
			receive(t, reads, "a read of the running turn")
			none(t, task.done, "returned while the turn runs")
			finish(tc.status)
			got := receive(t, task.done, "the injector")
			if got.err != nil || got.res == nil {
				t.Fatalf("injector = %+v, %v", got.res, got.err)
			}
			if got.res.Text != tc.text || got.res.IsError != (tc.failure != "") || strings.Join(got.res.Errors, "") != tc.failure || got.res.SessionID != "t-1" {
				t.Errorf("result = %+v", got.res)
			}
		})
	}
}

// An error, unlike nil, keeps the pump from interrupting the agent's turn: see
// TestSessionRouterInjectErrorNeverAborts.
func TestCodexTaskTimingOutInATurnItSteeredFails(t *testing.T) {
	f := newCodexFixture(t, true, "")
	w := f.adopted(usedThread("t-1"))
	sent := w.sends(accept)
	task := f.runTask()
	msg := receive(t, sent, "the task")
	_, reads := f.serveTurn(w, msg.id, "typed")
	receive(t, reads, "a read of the running turn")
	task.cancel()
	if got := receive(t, task.done, "the injector"); got.res != nil || !errors.Is(got.err, context.Canceled) {
		t.Errorf("injector = %+v, %v; want ctx's error", got.res, got.err)
	}
	none(t, task.pasted, "pasted")
}

func TestCodexTaskRefusedIsPasted(t *testing.T) {
	f := newCodexFixture(t, true, "")
	sent := f.adopted(freshThread("t-1")).sends(refuse)
	task := f.runTask()
	receive(t, sent, "the task")
	if got := receive(t, task.done, "the injector"); got.res != nil || got.err != nil {
		t.Errorf("injector = %+v, %v", got.res, got.err)
	}
	if got := receive(t, task.pasted, "the paste"); got != "leo-"+codexTestAgent+"|"+testTaskPrompt {
		t.Errorf("pasted %q", got)
	}
}

func TestCodexTaskThatMayHaveArrivedFails(t *testing.T) {
	f := newCodexFixture(t, true, "")
	sent := f.adopted(freshThread("t-1")).sends(func(c apptest.Call) { c.Drop() })
	task := f.runTask()
	receive(t, sent, "the task")
	if got := receive(t, task.done, "the injector"); !errors.Is(got.err, codexapp.ErrDeliveryUnknown) {
		t.Errorf("injector = %+v, %v; want ErrDeliveryUnknown", got.res, got.err)
	}
	none(t, task.pasted, "a possibly delivered task was pasted")
}

func TestCodexTaskWithoutAppServerIsPasted(t *testing.T) {
	f := newCodexFixture(t, false, "")
	f.spawn()
	task := f.runTask()
	if got := receive(t, task.done, "the injector"); got.res != nil || got.err != nil {
		t.Errorf("injector = %+v, %v", got.res, got.err)
	}
	receive(t, task.pasted, "the paste")
}
