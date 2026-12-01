package web

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/config"
)

// A JSON write goes through Mutate → config.Save, which patches leo.yaml:
// comments and keys the struct does not read survive outside the edit.
func TestMutateKeepsCommentsAndUnknownKeysOutsideTheEdit(t *testing.T) {
	h := newAPIHarness(t)
	commented := "# hand-maintained\n" + strings.Replace(configAPIFixtureYAML,
		"  reviewer:\n    model: haiku\n", "  # the reviewer\n  reviewer:\n    model: haiku\n    future_field: x\n", 1)
	if err := os.WriteFile(h.path, []byte(commented), 0o600); err != nil {
		t.Fatal(err)
	}

	wantStatus(t, h.put("/config/templates/coder", map[string]any{"model": "sonnet"}), http.StatusOK)

	got := h.fileBytes()
	want := strings.Replace(commented, "    model: opus\n    workspace: /tmp/coder\n", "    model: sonnet\n    workspace: /tmp/coder\n", 1)
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// A write that lands on disk between Mutate's load and its save (another
// process: the CLI, an editor) is not overwritten: Mutate reports a 409 with
// the revision now on disk.
func TestMutateConcurrentFileChangeIsAConflict(t *testing.T) {
	svc, path := newConfigService(t, nil)
	const concurrent = "defaults:\n  model: haiku\n  max_turns: 3\n"

	_, err := svc.Mutate(mutateOpts{}, func(cfg *config.Config) error {
		cfg.Defaults.Model = "opus"
		return os.WriteFile(path, []byte(concurrent), 0o600)
	})
	ce := mustConfigError(t, err)
	if ce.Status != http.StatusConflict || ce.Code != CodeRevisionMismatch {
		t.Fatalf("got %d %q, want 409 revision_mismatch", ce.Status, ce.Code)
	}
	if data, ok := ce.Data.(map[string]string); !ok || data["revision"] != revisionOnDisk(t, path) {
		t.Errorf("409 data = %#v, want the current revision", ce.Data)
	}
	if got, _ := os.ReadFile(path); string(got) != concurrent {
		t.Errorf("concurrent write overwritten:\n%s", got)
	}
}
