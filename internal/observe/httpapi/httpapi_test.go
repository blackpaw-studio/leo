package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/brief"
	"github.com/blackpaw-studio/leo/internal/observe"
)

type fakeTicker struct{ ch chan time.Time }

func (t *fakeTicker) C() <-chan time.Time { return t.ch }
func (t *fakeTicker) Stop()               {}

type fakeClock struct {
	now      time.Time
	ticker   *fakeTicker
	duration time.Duration
}

func (c *fakeClock) Now() time.Time { return c.now }
func (c *fakeClock) NewTicker(d time.Duration) Ticker {
	c.duration = d
	return c.ticker
}

type notifyingWriter struct {
	header http.Header
	bytes.Buffer
	flushed chan struct{}
}

func (w *notifyingWriter) Header() http.Header { return w.header }
func (w *notifyingWriter) WriteHeader(int)     {}
func (w *notifyingWriter) Flush() {
	select {
	case w.flushed <- struct{}{}:
	default:
	}
}

func TestServeEventsHelloFirstAndDefaultPingCadence(t *testing.T) {
	clock := &fakeClock{now: time.Unix(100, 0), ticker: &fakeTicker{ch: make(chan time.Time)}}
	w := &notifyingWriter{header: make(http.Header), flushed: make(chan struct{}, 2)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		ServeEvents(w, httptest.NewRequest(http.MethodGet, "/events", nil).WithContext(ctx), EventsOptions{Clock: clock})
		close(done)
	}()
	<-w.flushed // hello
	clock.ticker.ch <- clock.now
	<-w.flushed // ping
	cancel()
	<-done
	if clock.duration != 20*time.Second {
		t.Fatalf("ticker duration = %s, want 20s", clock.duration)
	}
	if got := w.String(); !strings.HasPrefix(got, "event: hello\n") || !strings.Contains(got, "\n\n: ping\n\n") {
		t.Fatalf("stream = %q, want hello first then ping", got)
	}
}

func TestWriteEventUsesNamedJSONFrame(t *testing.T) {
	var b bytes.Buffer
	if err := WriteEvent(&b, "agent_stopped", map[string]string{"agent": "a"}); err != nil {
		t.Fatal(err)
	}
	if got, want := b.String(), "event: agent_stopped\ndata: {\"agent\":\"a\"}\n\n"; got != want {
		t.Fatalf("frame = %q, want %q", got, want)
	}
}

func TestServeEventsHelloCarriesBootID(t *testing.T) {
	for _, tc := range []struct {
		name, opt, want string
	}{
		{"explicit", "boot-123", "boot-123"},
		{"process default", "", BootID()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := &fakeClock{now: time.Unix(100, 0), ticker: &fakeTicker{ch: make(chan time.Time)}}
			w := &notifyingWriter{header: make(http.Header), flushed: make(chan struct{}, 2)}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				ServeEvents(w, httptest.NewRequest(http.MethodGet, "/events", nil).WithContext(ctx), EventsOptions{Clock: clock, BootID: tc.opt})
				close(done)
			}()
			<-w.flushed
			cancel()
			<-done
			if tc.want == "" || !strings.Contains(w.String(), `"boot_id":"`+tc.want+`"`) {
				t.Fatalf("hello = %q, want boot_id %q", w.String(), tc.want)
			}
		})
	}
}

func TestBootIDIsStableWithinProcess(t *testing.T) {
	first, second := BootID(), BootID()
	if first == "" || first != second {
		t.Fatalf("BootID() = %q then %q, want stable non-empty", first, second)
	}
}

func TestServeEventsHelloAdvertisesFeatures(t *testing.T) {
	clock := &fakeClock{now: time.Unix(100, 0), ticker: &fakeTicker{ch: make(chan time.Time)}}
	w := &notifyingWriter{header: make(http.Header), flushed: make(chan struct{}, 2)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		ServeEvents(w, httptest.NewRequest(http.MethodGet, "/events", nil).WithContext(ctx), EventsOptions{Clock: clock})
		close(done)
	}()
	<-w.flushed
	cancel()
	<-done
	want := `"features":["bridge_turns","attention_reason","dispatch_tree","agent_usage","agent_control","dispatch_attach","dispatch_removed","state_seq","attach_dispatch_placement","dispatch_placement_live","agent_environments","chat.questions","machine_stats","config_api","agent_status_restoring","client_tools","agent_appearance","agent_move","agent_move_fresh_session","agent_progress","agent_shell","agent_seen","chat.open_asks","attention.turn_failed","agent_brief","sidebar_layout","section_rules","presence","sidebar_hide_stopped","turn_snapshots"]`
	if !strings.Contains(w.String(), want) {
		t.Fatalf("hello = %q, want %s", w.String(), want)
	}
}

func TestPayloadForHidesAttentionContentOnActivityAndSpawnedFrames(t *testing.T) {
	att := &observe.AgentAttention{State: observe.AttentionNeedsInput, Reason: &observe.AttentionReason{Tool: "Bash", Detail: "rm", Input: "rm -rf x"}}
	activity := observe.Event{Type: observe.EventAgentActivity, Payload: &observe.AgentActivityPayload{Agent: "a", Attention: att}}
	spawned := observe.Event{Type: observe.EventAgentSpawned, Payload: &observe.AgentSpawnedPayload{Agent: observe.Agent{Name: "a", Attention: att}}}

	for _, ev := range []observe.Event{activity, spawned} {
		hidden, _ := json.Marshal(payloadFor(ev, EventsOptions{HideAttentionContent: true}))
		shown, _ := json.Marshal(payloadFor(ev, EventsOptions{}))
		if strings.Contains(string(hidden), "rm -rf x") || strings.Contains(string(hidden), `"detail"`) || !strings.Contains(string(hidden), `"tool":"Bash"`) {
			t.Errorf("%s hidden = %s, want input and detail gone, tool kept", ev.Type, hidden)
		}
		if !strings.Contains(string(shown), "rm -rf x") || !strings.Contains(string(shown), `"detail":"rm"`) {
			t.Errorf("%s shown = %s, want input and detail for an allowed reader", ev.Type, shown)
		}
	}
	if att.Reason.Input != "rm -rf x" || att.Reason.Detail != "rm" {
		t.Fatal("redaction mutated the payload shared with other subscribers")
	}
}

// An agent_spawned frame now carries the agent's brief (a respawn or a live
// rename announces the stored one); a reader that may not see content never
// gets it.
func TestPayloadForHidesTheBriefOnSpawnedFrames(t *testing.T) {
	spawned := observe.Event{Type: observe.EventAgentSpawned, Payload: &observe.AgentSpawnedPayload{Agent: observe.Agent{Name: "a", Brief: &brief.Brief{Goal: "secret goal"}}}}

	hidden, _ := json.Marshal(payloadFor(spawned, EventsOptions{HideAttentionContent: true}))
	shown, _ := json.Marshal(payloadFor(spawned, EventsOptions{}))

	if strings.Contains(string(hidden), "secret goal") || strings.Contains(string(hidden), `"brief"`) {
		t.Errorf("hidden = %s, want no brief", hidden)
	}
	if !strings.Contains(string(shown), `"goal":"secret goal"`) {
		t.Errorf("shown = %s, want the brief for an allowed reader", shown)
	}
}
