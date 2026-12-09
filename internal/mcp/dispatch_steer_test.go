package mcp

import (
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/leotools"
)

// A send to a running dispatch steers it: the result names the steer's own
// turn id and the turn it went into, and says not to re-send.
func TestSendDispatchRendersSteeredInto(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		want       []string
	}{
		{"delivered", `{"turn_id":"d-test#2","delivered":true,"steered_into":"d-test#1"}`, []string{"d-test#2", "steered into turn #1", "leo_wait on d-test#2"}},
		{"awaiting ack", `{"turn_id":"d-test#2","delivered":false,"steered_into":"d-test#1"}`, []string{"d-test#2", "steered into turn #1", "do NOT re-send", "leo_wait on d-test#2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newFakeDaemon(func(method, path string, _ []byte) (int, string) {
				if method == "POST" && path == "/api/dispatch/d-test/send" {
					return 200, `{"ok":true,"data":` + tc.data + `}`
				}
				return 404, `{"ok":false,"error":"nope"}`
			})
			defer d.close()
			reg := newRegistry(newDaemonClient(d.port(), "tok"), "assistant", leotools.Permissions{})
			got, err := callTool(reg, "leo_send_dispatch", map[string]any{"id": "d-test", "message": "go left"})
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Fatalf("result = %q, want it to contain %q", got, w)
				}
			}
		})
	}
}

func TestSendDispatchDescriptionAllowsSteering(t *testing.T) {
	reg := newRegistry(newDaemonClient("0", ""), "assistant", leotools.Permissions{})
	desc := findTool(t, reg, "leo_send_dispatch").Description
	if strings.Contains(desc, "Never send while a turn is running") || !strings.Contains(desc, "steer") {
		t.Fatalf("description = %q, want steering described and the running-turn ban gone", desc)
	}
}
