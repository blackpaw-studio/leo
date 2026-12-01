package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Save patches the leo.yaml it loaded: only the subtrees a write changed are
// re-encoded, so comments, keys this version does not read, legacy keys and
// ~ paths elsewhere survive.

const preserveYAML = `# leo config, hand-maintained
defaults:
  model: sonnet
  max_turns: 15

templates:
  # main agent
  assistant:
    workspace: ~/agents/assistant # home-relative
    remote_control: true
    future_field: on
    harness_options:
      remote_control: true

  # reviewer
  reviewer:
    model: haiku
`

func writePreserveFixture(t *testing.T, content string) string {
	t.Helper()
	return writeFile(t, t.TempDir(), "leo.yaml", content)
}

func mustSave(t *testing.T, path string, cfg *Config) string {
	t.Helper()
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	return readFile(t, path)
}

func TestSaveUnchangedConfigLeavesFileByteIdentical(t *testing.T) {
	path := writePreserveFixture(t, preserveYAML)
	before, _ := os.Stat(path)
	if got := mustSave(t, path, mustLoad(t, path)); got != preserveYAML {
		t.Errorf("unchanged save rewrote the file:\n%s", got)
	}
	after, _ := os.Stat(path)
	if !os.SameFile(before, after) {
		t.Error("unchanged save replaced the file")
	}
}

func TestSaveAddedEntryLeavesEverythingElseAsWritten(t *testing.T) {
	path := writePreserveFixture(t, preserveYAML)
	cfg := mustLoad(t, path)
	cfg.Templates["coder"] = TemplateConfig{Model: "opus"}

	got := mustSave(t, path, cfg)
	want := preserveYAML + "\n  coder:\n    model: opus\n"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestSaveChangedFieldKeepsSiblingsAsWritten(t *testing.T) {
	path := writePreserveFixture(t, preserveYAML)
	cfg := mustLoad(t, path)
	r := cfg.Templates["assistant"]
	r.Model = "opus"
	cfg.Templates["assistant"] = r

	got := mustSave(t, path, cfg)
	want := strings.Replace(preserveYAML, "      remote_control: true\n\n", "      remote_control: true\n    model: opus\n\n", 1)
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestSaveDeletedEntryTakesItsCommentAndOneSeparator(t *testing.T) {
	path := writePreserveFixture(t, preserveYAML)
	cfg := mustLoad(t, path)
	delete(cfg.Templates, "reviewer")

	got := mustSave(t, path, cfg)
	want := strings.TrimSuffix(preserveYAML, "\n  # reviewer\n  reviewer:\n    model: haiku\n")
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestSaveCommentOnlyFileKeepsTheComments(t *testing.T) {
	const comments = "# managed by hand\n# see docs\n"
	path := writePreserveFixture(t, comments)
	cfg := mustLoad(t, path)
	cfg.Defaults = DefaultsConfig{Model: "sonnet", MaxTurns: 15}

	got := mustSave(t, path, cfg)
	if !strings.HasPrefix(got, comments) {
		t.Errorf("comments lost:\n%s", got)
	}
	if reloaded := mustLoad(t, path); reloaded.Defaults.Model != "sonnet" || reloaded.Defaults.MaxTurns != 15 {
		t.Errorf("defaults = %+v", reloaded.Defaults)
	}
}

func TestSaveWithoutAFileWritesTheConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leo.yaml")
	cfg := &Config{Defaults: DefaultsConfig{Model: "sonnet", MaxTurns: 15}}
	mustSave(t, path, cfg)
	if reloaded := mustLoad(t, path); reloaded.Defaults.Model != "sonnet" {
		t.Errorf("defaults = %+v", reloaded.Defaults)
	}
}

func TestSaveCRLFFileKeepsCommentsKeysAndLineEndings(t *testing.T) {
	crlf := strings.ReplaceAll(preserveYAML, "\n", "\r\n")
	path := writePreserveFixture(t, crlf)
	cfg := mustLoad(t, path)
	cfg.Templates["coder"] = TemplateConfig{Model: "opus"}

	got := mustSave(t, path, cfg)
	for _, keep := range []string{"# leo config, hand-maintained", "# main agent", "future_field: on", "workspace: ~/agents/assistant", "    remote_control: true"} {
		if !strings.Contains(got, keep) {
			t.Errorf("lost %q:\n%s", keep, got)
		}
	}
	if strings.Count(got, "\n") != strings.Count(got, "\r\n") {
		t.Errorf("line endings not kept as CRLF:\n%q", got)
	}
	if mustLoad(t, path).Templates["coder"].Model != "opus" {
		t.Error("added template missing")
	}
}

// A splice that does not decode to the intended config falls back to
// re-encoding the patched document, which still keeps comments and keys.
func TestSaveFallsBackWhenTheSpliceDoesNotVerify(t *testing.T) {
	prev := spliceDocument
	t.Cleanup(func() { spliceDocument = prev })
	spliceDocument = func(p docPatch) ([]byte, bool) { return []byte("defaults:\n  model: haiku\n"), true }

	path := writePreserveFixture(t, preserveYAML)
	cfg := mustLoad(t, path)
	cfg.Templates["coder"] = TemplateConfig{Model: "opus"}

	got := mustSave(t, path, cfg)
	for _, keep := range []string{"# main agent", "future_field: on", "workspace: ~/agents/assistant", "    remote_control: true"} {
		if !strings.Contains(got, keep) {
			t.Errorf("lost %q:\n%s", keep, got)
		}
	}
	reloaded := mustLoad(t, path)
	if reloaded.Templates["coder"].Model != "opus" || reloaded.Defaults.Model != "sonnet" {
		t.Errorf("reloaded = %+v / %+v", reloaded.Templates, reloaded.Defaults)
	}
}

// When neither the splice nor the re-encoded document verifies, Save still
// writes the intended config.
func TestSaveFallsBackToTheTypedConfigWhenNothingVerifies(t *testing.T) {
	prevSplice, prevEncode := spliceDocument, encodeDocument
	t.Cleanup(func() { spliceDocument, encodeDocument = prevSplice, prevEncode })
	bad := func(docPatch) ([]byte, bool) { return []byte("defaults:\n  model: haiku\n"), true }
	spliceDocument, encodeDocument = bad, bad

	path := writePreserveFixture(t, preserveYAML)
	cfg := mustLoad(t, path)
	cfg.Templates["coder"] = TemplateConfig{Model: "opus"}
	mustSave(t, path, cfg)

	reloaded := mustLoad(t, path)
	if reloaded.Templates["coder"].Model != "opus" || reloaded.Defaults.Model != "sonnet" {
		t.Errorf("reloaded = %+v / %+v", reloaded.Templates, reloaded.Defaults)
	}
}

func TestSaveRefusesWhenTheFileChangedSinceLoad(t *testing.T) {
	path := writePreserveFixture(t, preserveYAML)
	cfg := mustLoad(t, path)
	cfg.Templates["coder"] = TemplateConfig{Model: "opus"}
	const concurrent = "defaults:\n  model: opus\n  max_turns: 3\n"
	if err := os.WriteFile(path, []byte(concurrent), 0o600); err != nil {
		t.Fatal(err)
	}

	err := Save(path, cfg)
	if !errors.Is(err, ErrConfigChanged) {
		t.Fatalf("Save = %v, want ErrConfigChanged", err)
	}
	if got := readFile(t, path); got != concurrent {
		t.Errorf("the concurrent write was overwritten:\n%s", got)
	}
}

func TestSaveTwiceFromOneLoad(t *testing.T) {
	path := writePreserveFixture(t, preserveYAML)
	cfg := mustLoad(t, path)
	cfg.Templates["coder"] = TemplateConfig{Model: "opus"}
	mustSave(t, path, cfg)
	cfg.Templates["writer"] = TemplateConfig{Model: "haiku"}

	got := mustSave(t, path, cfg)
	if !strings.Contains(got, "# main agent") || mustLoad(t, path).Templates["writer"].Model != "haiku" {
		t.Errorf("second save:\n%s", got)
	}
}

func TestSaveToAnotherPathWritesTheConfigThere(t *testing.T) {
	path := writePreserveFixture(t, preserveYAML)
	other := writeFile(t, t.TempDir(), "leo.yaml", "defaults:\n  model: opus\n")
	cfg := mustLoad(t, path)

	mustSave(t, other, cfg)
	if got := mustLoad(t, other); got.Templates["reviewer"].Model != "haiku" {
		t.Errorf("templates = %+v", got.Templates)
	}
}

func TestSaveSplitLeoSideKeepsCommentsAndUnknownKeys(t *testing.T) {
	dir := t.TempDir()
	leo := "# local overrides\ntemplates_file: shared.yaml\nfuture_section: {a: 1}\ntemplates:\n  mine: # mine\n    model: haiku\n    future_field: x\n"
	leoPath := writeFile(t, dir, "leo.yaml", leo)
	writeFile(t, dir, "shared.yaml", splitSharedYAML)
	cfg := mustLoad(t, leoPath)
	cfg.Templates["extra"] = TemplateConfig{Model: "opus"}

	got := mustSave(t, leoPath, cfg)
	if want := leo + "  extra:\n    model: opus\n"; got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if shared := readFile(t, filepath.Join(dir, "shared.yaml")); shared != splitSharedYAML {
		t.Errorf("shared file touched:\n%s", shared)
	}
}

func TestSaveSplitRefusesWhenTheSharedFileChanged(t *testing.T) {
	f := newSplitFixture(t)
	cfg := f.load(t)
	th := cfg.Templates["theirs"]
	th.Model = "haiku"
	cfg.Templates["theirs"] = th
	const concurrent = "templates:\n  theirs:\n    model: sonnet\n"
	if err := os.WriteFile(f.sharedPath, []byte(concurrent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Save(f.leoPath, cfg); !errors.Is(err, ErrConfigChanged) {
		t.Fatalf("Save = %v, want ErrConfigChanged", err)
	}
	if got := readFile(t, f.sharedPath); got != concurrent {
		t.Errorf("shared file overwritten:\n%s", got)
	}
}

func TestFollowerSaveKeepsCommentsAndUnknownKeys(t *testing.T) {
	local := "# follower overrides\nfuture_section: {a: 1}\ntemplates:\n  mine: # mine\n    model: haiku\n    future_field: x\n"
	path := followerOnDisk(t, saveLeadYAML, local)
	cfg := mustLoad(t, path)
	cfg.Templates["extra"] = TemplateConfig{Model: "opus"}

	got := mustSave(t, path, cfg)
	if want := followerHeader + local + "  extra:\n    model: opus\n"; got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// The `tasks: {}` the struct always writes grows into a block mapping, not a
// one-line flow one.
func TestSaveFirstEntryInAnEmptyFlowMappingIsBlockStyle(t *testing.T) {
	path := writePreserveFixture(t, "defaults:\n  model: sonnet\n  max_turns: 15\ntasks: {}\n")
	cfg := mustLoad(t, path)
	cfg.Tasks["hb"] = TaskConfig{Schedule: "0 * * * *", PromptFile: "hb.md"}

	got := mustSave(t, path, cfg)
	want := "defaults:\n  model: sonnet\n  max_turns: 15\ntasks:\n  hb:\n    schedule: 0 * * * *\n    prompt_file: hb.md\n    enabled: false\n"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// A save that changes nothing skips the write but still tightens a
// broader-than-0600 leo.yaml: it can hold env secrets.
func TestUnchangedSaveTightensFileMode(t *testing.T) {
	cases := []struct {
		name string
		path func(t *testing.T) string
	}{
		{"plain", func(t *testing.T) string { return writePreserveFixture(t, preserveYAML) }},
		{"follower", func(t *testing.T) string { return followerOnDisk(t, saveLeadYAML, saveLocalYAML) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.path(t)
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
			before := readFile(t, path)
			if got := mustSave(t, path, mustLoad(t, path)); got != before {
				t.Errorf("unchanged save rewrote the file:\n%s", got)
			}
			fi, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := fi.Mode().Perm(); got != 0o600 {
				t.Errorf("mode = %o, want 600", got)
			}
		})
	}
}
