package web

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blackpaw-studio/leo/internal/config"
)

const noDelegationYAML = `defaults:
  model: sonnet
templates:
  coder:
    model: opus
`

func newNoDelegationHarness(t *testing.T, yamlText string) *apiHarness {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "leo.yaml")
	if err := os.WriteFile(path, []byte(yamlText), 0o600); err != nil {
		t.Fatal(err)
	}
	return newAPIHarnessOver(t, NewConfigService(ConfigServiceOptions{ConfigPath: path}), path, "")
}

func TestProfileAddCreatesDelegationBlockWhenAbsent(t *testing.T) {
	h := newNoDelegationHarness(t, noDelegationYAML)
	res := h.do(http.MethodPost, "/config/delegation/profiles", liveRev(t, h), map[string]any{"name": "balanced"})
	wantStatus(t, res, http.StatusCreated)

	cfg := h.loadConfig()
	d := cfg.Delegation
	if d == nil || d.ActiveProfile != "balanced" || !hasProfile(d, "balanced") {
		t.Fatalf("delegation = %+v", d)
	}
	if d.Enabled != nil {
		t.Errorf("enabled must stay absent, got %v", *d.Enabled)
	}
	if cfg.Templates["coder"].Model != "opus" {
		t.Error("existing config lost")
	}

	wantStatus(t, h.do(http.MethodPost, "/config/delegation/roles", liveRev(t, h), map[string]any{"name": "plan", "template": "coder"}), http.StatusCreated)
	wantStatus(t, h.do(http.MethodPut, "/config/delegation/profiles/balanced/roles/plan", liveRev(t, h), map[string]any{"template": "coder", "model": "opus"}), http.StatusOK)
	got := h.loadConfig().Delegation.Profiles["balanced"].Roles["plan"]
	if got.Template != "coder" || got.Model != "opus" {
		t.Errorf("cell = %+v", got)
	}
}

func TestProfileAddStaleIfMatchWhenDelegationAbsent(t *testing.T) {
	h := newNoDelegationHarness(t, noDelegationYAML)
	res := h.do(http.MethodPost, "/config/delegation/profiles", "deadbeef", map[string]any{"name": "balanced"})
	wantStatus(t, res, http.StatusConflict)
	if h.loadConfig().Delegation != nil {
		t.Error("stale write must not create the block")
	}
}

func TestOtherDelegationWritesStay404WhenAbsent(t *testing.T) {
	h := newNoDelegationHarness(t, noDelegationYAML)
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPut, "/config/delegation/active", map[string]any{"profile": "x"}},
		{http.MethodPost, "/config/delegation/roles", map[string]any{"name": "r", "template": "coder"}},
		{http.MethodPut, "/config/delegation/enabled", map[string]any{"enabled": true}},
	} {
		res := h.do(c.method, c.path, liveRev(t, h), c.body)
		wantStatus(t, res, http.StatusNotFound)
	}
}

func TestProfileAddCreatesDelegationBlockBesideTemplatesFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "shared.yaml"), []byte("templates:\n  shared1:\n    model: opus\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newNoDelegationHarness(t, "defaults:\n  model: sonnet\ntemplates_file: "+filepath.Join(dir, "shared.yaml")+"\n")
	wantStatus(t, h.do(http.MethodPost, "/config/delegation/profiles", liveRev(t, h), map[string]any{"name": "p"}), http.StatusCreated)
	cfg, err := config.Load(h.path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Delegation == nil || cfg.Delegation.ActiveProfile != "p" {
		t.Fatalf("delegation = %+v", cfg.Delegation)
	}
	if _, ok := cfg.Templates["shared1"]; !ok {
		t.Error("shared template lost")
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "shared.yaml"))
	if string(raw) != "templates:\n  shared1:\n    model: opus\n" {
		t.Errorf("shared file rewritten: %q", raw)
	}
}

func liveRev(t *testing.T, h *apiHarness) string {
	t.Helper()
	_, rev, err := config.LoadWithRevision(h.path)
	if err != nil {
		t.Fatal(err)
	}
	return rev
}

func TestProfileAddActivatesOnlyWhenItCreatesTheBlock(t *testing.T) {
	created := newNoDelegationHarness(t, noDelegationYAML)
	wantStatus(t, created.do(http.MethodPost, "/config/delegation/profiles", liveRev(t, created), map[string]any{"name": "first"}), http.StatusCreated)
	if got := created.loadConfig().Delegation.ActiveProfile; got != "first" {
		t.Errorf("created block: active_profile = %q, want first", got)
	}

	existing := newAPIHarness(t) // fixture already has active_profile: fast
	wantStatus(t, existing.do(http.MethodPost, "/config/delegation/profiles", liveRev(t, existing), map[string]any{"name": "extra"}), http.StatusCreated)
	d := existing.loadConfig().Delegation
	if d.ActiveProfile != "fast" || !hasProfile(d, "extra") {
		t.Errorf("existing block: active_profile = %q, profiles = %v; want fast kept and extra added", d.ActiveProfile, d.Profiles)
	}
}

// Creating the block must leave the rest of the file as the user wrote it.
func TestProfileAddKeepsCommentsAndUnknownKeysOutsideTheNewBlock(t *testing.T) {
	const src = "# my leo config\n# keep this header\ndefaults:\n  model: sonnet   # trailing note\nx-desktop:\n  window: wide\n  tabs: [a, b]\ntemplates:\n  coder:\n    model: opus\n"
	h := newNoDelegationHarness(t, src)
	wantStatus(t, h.do(http.MethodPost, "/config/delegation/profiles", liveRev(t, h), map[string]any{"name": "p"}), http.StatusCreated)
	got, err := os.ReadFile(h.path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(got), src) {
		t.Fatalf("file outside the new block changed:\n%s", got)
	}
	tail := strings.TrimPrefix(string(got), src)
	if !strings.HasPrefix(tail, "delegation:\n") {
		t.Errorf("new block not appended as a top-level key:\n%s", tail)
	}
	if h.loadConfig().Delegation.ActiveProfile != "p" {
		t.Error("block not loadable")
	}
}
