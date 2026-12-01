package setup

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/web"
)

// Repro for "config API writes lose user data": a config written by `leo
// setup` (no templates_file), then POST + PUT of a new template through the
// JSON config API. The invariant: the write may add the new template's lines
// and nothing else; every byte outside that entry stays as it was.
//
// The setup output alone round-trips (first case). The others are the same
// file after an ordinary hand edit to the untouched assistant entry or the
// document; each is lost because config.Save re-marshals the typed struct.
func TestConfigAPITemplateAddPreservesUntouchedSetupConfig(t *testing.T) {
	cases := []struct {
		name string
		edit func(setupYAML string) string
	}{
		{"setup output as written", func(s string) string { return s }},
		// What setup wrote before v0.8.0 moved claude knobs under
		// harness_options; since #116 the loader ignores the flat key.
		{"legacy flat remote_control on assistant", func(s string) string {
			return strings.Replace(s, "        harness_options:\n            remote_control: true\n",
				"        remote_control: true\n", 1)
		}},
		{"comment on assistant", func(s string) string {
			return insertUnder(s, "    assistant:\n", "        # my main agent\n")
		}},
		{"key this leo version does not know", func(s string) string {
			return insertUnder(s, "    assistant:\n", "        future_field: on\n")
		}},
		{"tilde workspace", func(s string) string {
			return replaceLine(s, "        workspace: ", "        workspace: ~/.leo/workspace\n")
		}},
		{"no tasks key", func(s string) string {
			return strings.Replace(s, "tasks: {}\n", "", 1)
		}},
		{"top-of-file comment", func(s string) string {
			return "# leo config — hand-maintained\n" + s
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeSetupConfig(t)
			setupYAML, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			before := tc.edit(string(setupYAML))
			if before == string(setupYAML) && tc.name != "setup output as written" {
				t.Fatalf("edit did not apply to setup output:\n%s", setupYAML)
			}
			if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
				t.Fatal(err)
			}

			api := newConfigAPI(t, path)
			api.call(http.MethodPost, "/config/templates", map[string]any{"name": "coder"}, http.StatusCreated)
			api.call(http.MethodPut, "/config/templates/coder",
				map[string]any{"values": map[string]any{"model": "opus"}}, http.StatusOK)

			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := withoutEntry(string(after), "coder"); got != before {
				t.Errorf("bytes outside the new template changed\n--- before\n%s--- after (coder removed)\n%s--- after\n%s",
					before, got, after)
			}
		})
	}
}

// writeSetupConfig writes leo.yaml exactly as the setup wizard does for a
// fresh home: buildConfig with no existing config, saved by config.Save.
func writeSetupConfig(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	cfg := buildConfig(filepath.Join(home, "workspace"), nil)
	cfg.HomePath = home
	path := filepath.Join(home, "leo.yaml")
	if err := config.Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "state"), 0o750); err != nil {
		t.Fatal(err)
	}
	return path
}

type configAPI struct {
	t   *testing.T
	mux *http.ServeMux
	rev string
}

func newConfigAPI(t *testing.T, path string) *configAPI {
	t.Helper()
	svc := web.NewConfigService(web.ConfigServiceOptions{ConfigPath: path})
	mux := http.NewServeMux()
	svc.RegisterConfigRoutes(mux, "", func(h http.HandlerFunc) http.HandlerFunc { return h })
	api := &configAPI{t: t, mux: mux}
	api.call(http.MethodGet, "/config/templates", nil, http.StatusOK)
	return api
}

// call sends one request with the last revision as If-Match and keeps the
// response's ETag for the next.
func (a *configAPI) call(method, path string, body any, want int) {
	a.t.Helper()
	var rdr *bytes.Reader
	if body == nil {
		rdr = bytes.NewReader(nil)
	} else {
		raw, err := json.Marshal(body)
		if err != nil {
			a.t.Fatal(err)
		}
		rdr = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, rdr)
	if a.rev != "" {
		req.Header.Set("If-Match", a.rev)
	}
	rec := httptest.NewRecorder()
	a.mux.ServeHTTP(rec, req)
	if rec.Code != want {
		a.t.Fatalf("%s %s = %d, want %d: %s", method, path, rec.Code, want, rec.Body.String())
	}
	a.rev = rec.Header().Get("ETag")
}

// insertUnder inserts add on the line after the first line equal to anchor.
func insertUnder(s, anchor, add string) string {
	return strings.Replace(s, anchor, anchor+add, 1)
}

// replaceLine replaces the first line starting with prefix by line.
func replaceLine(s, prefix, line string) string {
	lines := strings.SplitAfter(s, "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, prefix) {
			lines[i] = line
			return strings.Join(lines, "")
		}
	}
	return s
}

// withoutEntry removes the mapping entry `name:` under templates (its key
// line and every following line indented deeper than the key).
func withoutEntry(s, name string) string {
	lines := strings.SplitAfter(s, "\n")
	out := make([]string, 0, len(lines))
	keyCol := -1
	for _, l := range lines {
		trimmed := strings.TrimLeft(l, " ")
		col := len(l) - len(trimmed)
		if keyCol >= 0 {
			if strings.TrimSpace(l) != "" && col > keyCol {
				continue
			}
			keyCol = -1
		}
		if col > 0 && (strings.HasPrefix(trimmed, name+":\n") || strings.HasPrefix(trimmed, name+": ")) {
			keyCol = col
			continue
		}
		out = append(out, l)
	}
	return strings.Join(out, "")
}

// Re-running setup over an existing leo.yaml rewrites it from the loaded
// config: every section, comment and unread key it had survives, and the
// default assistant is added only when missing.
func TestSetupRerunKeepsTheExistingConfig(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "leo.yaml")
	const existingYAML = `# hand-maintained
defaults:
  model: opus
  max_turns: 9
future_section: {a: 1}
templates:
  coding: # mine
    model: sonnet
    remote_control: true
environments:
  base:
    A: "1"
delegation:
  roles:
    coder:
      use_for: writing code
tasks: {}
`
	if err := os.WriteFile(path, []byte(existingYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	existing, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}

	cfg := buildConfig(filepath.Join(home, "workspace"), existing)
	cfg.HomePath = home
	if err := config.Save(path, cfg); err != nil {
		t.Fatal(err)
	}

	got, _ := os.ReadFile(path)
	want := strings.Replace(existingYAML, "    remote_control: true\n",
		"    remote_control: true\n  assistant:\n    workspace: "+filepath.Join(home, "workspace")+"\n    harness_options:\n      remote_control: true\n", 1)
	if string(got) != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}
