package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/blackpaw-studio/leo/internal/codexapp"
	"github.com/blackpaw-studio/leo/internal/codexapp/apptest"
	"github.com/blackpaw-studio/leo/internal/harness/tmuxtui"
	"github.com/blackpaw-studio/leo/internal/tmux"
)

const testOpening = "say hello"

func withOpening(s *spawnSpec) { s.OpeningPrompt = testOpening }

// pastes records what is typed into the pane.
func (f *codexFixture) pastes() <-chan string {
	pasted := make(chan string, 8)
	f.t.Cleanup(tmuxtui.SetInjectPromptForTest(func(_ context.Context, _, _, body string, _ tmux.Profile) error {
		pasted <- body
		return nil
	}))
	return pasted
}

type sentMessage struct{ id, text string }

// sends records what reaches the app-server, answering each with answer.
func (w *fakeWrapper) sends(answer func(apptest.Call)) <-chan sentMessage {
	sent := make(chan sentMessage, 8)
	w.srv.Handle("turn/start", func(c apptest.Call) {
		var p struct {
			ID    string `json:"clientUserMessageId"`
			Input []struct {
				Text string `json:"text"`
			} `json:"input"`
		}
		_ = json.Unmarshal(c.Params, &p)
		sent <- sentMessage{id: p.ID, text: p.Input[0].Text}
		answer(c)
	})
	return sent
}

func accept(c apptest.Call) { c.Reply(map[string]any{"turn": map[string]any{"id": "u-1"}}) }
func refuse(c apptest.Call) { c.Fail(-32600, "no") }

func freshThread(id string) codexapp.Status {
	return codexapp.Status{Mode: codexapp.ModeAppServer, Thread: id}
}

func none[T any](t *testing.T, ch <-chan T, what string) {
	t.Helper()
	select {
	case v := <-ch:
		t.Errorf("%s: %v", what, v)
	default:
	}
}

func TestCodexOpeningIsSentOverTheSocket(t *testing.T) {
	f := newCodexFixture(t, true, "")
	pasted := f.pastes()
	f.spawn(withOpening)
	launch := f.launched(1)
	// Hold the wrapper's status back until the server can record the send.
	w := f.wrap(launch, codexapp.Status{})
	sent := w.sends(accept)
	if err := launch.WriteStatus(freshThread("t-1")); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, sent, "the opening"); got != (sentMessage{"opening-" + launch.ID, testOpening}) {
		t.Errorf("sent %+v", got)
	}
	f.stopStarts()
	none(t, sent, "the opening was sent again")
	none(t, pasted, "the opening was also pasted")
}

// stopStarts waits until every opening has been dealt with.
func (f *codexFixture) stopStarts() {
	f.t.Helper()
	f.sv.starts.Wait()
}

// A thread that has had a turn has had its opening, whatever the store says.
func TestCodexOpeningIsNotRepeatedAfterAdoption(t *testing.T) {
	f := newCodexFixture(t, true, "")
	pasted := f.pastes()
	launch := f.newLaunch()
	f.adoptable(launch.Socket())
	w := f.wrap(launch, usedThread("t-1"))
	sent := w.sends(accept)
	f.spawn(adopting, withOpening)
	f.settled()
	f.stopStarts()
	none(t, sent, "the opening was sent again")
	none(t, pasted, "the opening was pasted again")
}

func TestCodexOpeningIsPastedWhenRefused(t *testing.T) {
	f := newCodexFixture(t, true, "")
	pasted := f.pastes()
	launch := f.newLaunch()
	f.adoptable(launch.Socket())
	sent := f.wrap(launch, freshThread("t-1")).sends(refuse)
	f.spawn(adopting, withOpening)
	receive(t, sent, "the opening")
	if got := receive(t, pasted, "the paste"); got != testOpening {
		t.Errorf("pasted %q", got)
	}
}

// The server may have taken it: pasting could run the opening twice.
func TestCodexOpeningIsNotPastedWhenUnknown(t *testing.T) {
	f := newCodexFixture(t, true, "")
	pasted := f.pastes()
	launch := f.newLaunch()
	f.adoptable(launch.Socket())
	sent := f.wrap(launch, freshThread("t-1")).sends(func(c apptest.Call) { c.Drop() })
	f.spawn(adopting, withOpening)
	receive(t, sent, "the opening")
	f.stopStarts()
	none(t, pasted, "a possibly delivered opening was pasted")
}

func TestCodexOpeningIsPastedInDirectMode(t *testing.T) {
	f := newCodexFixture(t, true, "")
	pasted := f.pastes()
	launch := f.newLaunch()
	f.adoptable(launch.Socket())
	f.wrap(launch, codexapp.Status{Mode: codexapp.ModeDirect, Reason: "test"})
	f.spawn(adopting, withOpening)
	if got := receive(t, pasted, "the paste"); got != testOpening {
		t.Errorf("pasted %q", got)
	}
}

// A launch that dies before anything could be sent leaves the opening for the
// next one.
func TestCodexOpeningSurvivesACrashBeforeAttach(t *testing.T) {
	f := newCodexFixture(t, true, "")
	f.pastes()
	f.spawn(withOpening)
	f.launched(1)
	f.crash()
	second := f.launched(2)
	w := f.wrap(second, codexapp.Status{})
	sent := w.sends(accept)
	if err := second.WriteStatus(freshThread("t-2")); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, sent, "the opening"); got.text != testOpening || got.id != "opening-"+second.ID {
		t.Errorf("sent %+v", got)
	}
}
