package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/config"
)

// The task handlers save through config.Save, which patches leo.yaml: a
// comment and a key the struct does not read (the fixture's legacy `agent:`
// section) survive every task write.
func TestTaskHandlersKeepCommentsAndUnknownKeys(t *testing.T) {
	cases := []struct {
		path string
		body any
	}{
		{"/task/add", TaskAddRequest{Name: "daily", Schedule: "0 9 * * *", PromptFile: "daily.md", Enabled: true}},
		{"/task/remove", TaskNameRequest{Name: "heartbeat"}},
		{"/task/disable", TaskNameRequest{Name: "heartbeat"}},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			cfgPath := writeTestConfig(t, t.TempDir())
			commented := "# hand-maintained\n" + strings.TrimPrefix(testConfigYAML, "\n")
			if err := os.WriteFile(cfgPath, []byte(commented), 0o600); err != nil {
				t.Fatal(err)
			}
			_, client := startTestServer(t, cfgPath)

			body, _ := json.Marshal(tc.body)
			resp, err := client.Post("http://localhost"+tc.path, "application/json", bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status %d", resp.StatusCode)
			}

			got, _ := os.ReadFile(cfgPath)
			for _, keep := range []string{"# hand-maintained\n", "agent:\n  name: test-agent\n"} {
				if !strings.Contains(string(got), keep) {
					t.Errorf("lost %q:\n%s", keep, got)
				}
			}
		})
	}
}

func TestWriteSaveErrorMapsAConcurrentChangeToConflict(t *testing.T) {
	cases := []struct {
		err  error
		want int
	}{
		{fmt.Errorf("writing config: %w", config.ErrConfigChanged), http.StatusConflict},
		{errors.New("disk full"), http.StatusInternalServerError},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		writeSaveError(rec, tc.err)
		if rec.Code != tc.want {
			t.Errorf("%v: status %d, want %d", tc.err, rec.Code, tc.want)
		}
	}
}
