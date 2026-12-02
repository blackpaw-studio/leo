package config

import (
	"strings"
	"testing"
)

func TestResolveTaskTargetExplicitTemplate(t *testing.T) {
	cfg := &Config{
		Templates: map[string]TemplateConfig{"assistant": {Workspace: "/w", Channels: []string{"plugin:a@b"}}},
		Tasks:     map[string]TaskConfig{"brief": {Runtime: "persistent", Template: "assistant", Channels: []string{"plugin:a@b"}}},
	}
	got, err := cfg.ResolveTaskTarget("brief")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if got.Agent != "assistant" || got.Kind != TargetTemplate || got.Template.Workspace != "/w" {
		t.Fatalf("got %+v", got)
	}
}

func TestResolveTaskTargetImplicit(t *testing.T) {
	cfg := &Config{Tasks: map[string]TaskConfig{"digest": {Runtime: "persistent", Workspace: "/tw", Model: "opus", Channels: []string{"plugin:a@b"}}}}
	got, err := cfg.ResolveTaskTarget("digest")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if got.Agent != "digest" || got.Kind != TargetImplicit || got.Template.Workspace != "/tw" || got.Template.Model != "opus" {
		t.Fatalf("got %+v", got)
	}
}

func TestResolveTaskTargetImplicitCarriesRuntimeFields(t *testing.T) {
	cfg := &Config{Tasks: map[string]TaskConfig{"digest": {
		Runtime:        "persistent",
		Workspace:      "/tw",
		Harness:        "codex",
		HarnessOptions: map[string]any{"permission_mode": "workspace-write"},
		Env:            LiteralEnv(map[string]string{"K": "V"}),
	}}}
	got, err := cfg.ResolveTaskTarget("digest")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if got.Agent != "digest" || got.Kind != TargetImplicit {
		t.Fatalf("got %+v", got)
	}
	tmpl := got.Template
	if tmpl.Harness != "codex" {
		t.Fatalf("expected harness carried, got %q", tmpl.Harness)
	}
	if tmpl.HarnessOptions["permission_mode"] != "workspace-write" {
		t.Fatalf("expected harness_options carried, got %+v", tmpl.HarnessOptions)
	}
	if tmpl.Env["K"] != Literal("V") {
		t.Fatalf("expected env carried, got %+v", tmpl.Env)
	}
}

func TestResolveTaskTargetMissingTemplate(t *testing.T) {
	cfg := &Config{Tasks: map[string]TaskConfig{"x": {Runtime: "persistent", Template: "nope"}}}
	if _, err := cfg.ResolveTaskTarget("x"); err == nil {
		t.Fatal("expected error for missing template")
	}
}

func TestResolveTaskTargetOneshotErrors(t *testing.T) {
	cfg := &Config{Tasks: map[string]TaskConfig{"o": {Runtime: "oneshot"}}}
	if _, err := cfg.ResolveTaskTarget("o"); err == nil {
		t.Fatal("expected error for non-persistent task")
	}
}

func TestValidateTaskTemplateMissing(t *testing.T) {
	cfg := &Config{
		Tasks: map[string]TaskConfig{
			"bad": {
				Runtime: "persistent", Template: "nope",
				Schedule: "0 7 * * *", PromptFile: "p.md",
			},
		},
	}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "templates.nope") {
		t.Fatalf("expected missing-template error, got %v", err)
	}
}

func TestValidateTaskTemplateChannelsSubset(t *testing.T) {
	cfg := &Config{
		Templates: map[string]TemplateConfig{
			"assistant": {Channels: []string{"plugin:a@b"}},
		},
		Tasks: map[string]TaskConfig{
			"bad": {
				Runtime: "persistent", Template: "assistant",
				Schedule: "0 7 * * *", PromptFile: "p.md",
				Channels: []string{"plugin:c@d"},
			},
		},
	}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "subset") {
		t.Fatalf("expected channel subset error, got %v", err)
	}
}

func TestValidateTaskTemplateDevChannelsSubset(t *testing.T) {
	cfg := &Config{
		Templates: map[string]TemplateConfig{
			"assistant": {DevChannels: []string{"plugin:a@b"}},
		},
		Tasks: map[string]TaskConfig{
			"bad": {
				Runtime: "persistent", Template: "assistant",
				Schedule: "0 7 * * *", PromptFile: "p.md",
				DevChannels: []string{"plugin:c@d"},
			},
		},
	}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "subset") {
		t.Fatalf("expected dev_channel subset error, got %v", err)
	}
}

func TestValidateTaskTemplateOneshotRejected(t *testing.T) {
	cfg := &Config{
		Templates: map[string]TemplateConfig{"assistant": {}},
		Tasks: map[string]TaskConfig{
			"bad": {
				Runtime: "oneshot", Template: "assistant",
				Schedule: "0 7 * * *", PromptFile: "p.md",
			},
		},
	}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "only valid when runtime: persistent") {
		t.Fatalf("expected runtime error, got %v", err)
	}
}

func TestResolveTaskTargetOwner(t *testing.T) {
	cfg := &Config{Tasks: map[string]TaskConfig{"promo": {
		Runtime: "persistent", Owner: "marketing", Workspace: "/ignored", Model: "opus",
	}}}
	got, err := cfg.ResolveTaskTarget("promo")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if got.Agent != "marketing" || got.Kind != TargetOwner {
		t.Fatalf("got %+v", got)
	}
	if got.Template.Workspace != "" || got.Template.Model != "" {
		t.Fatalf("owner target must not synthesize a template from the task: %+v", got.Template)
	}
}

func TestResolveTaskTargetOwnerEqualsTemplate(t *testing.T) {
	cfg := &Config{
		Templates: map[string]TemplateConfig{"assistant": {Workspace: "/w"}},
		Tasks:     map[string]TaskConfig{"brief": {Runtime: "persistent", Template: "assistant", Owner: "assistant"}},
	}
	got, err := cfg.ResolveTaskTarget("brief")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if got.Agent != "assistant" || got.Kind != TargetTemplate || got.Template.Workspace != "/w" {
		t.Fatalf("got %+v", got)
	}
}

func TestResolveTaskTargetOwnerTemplateMismatchErrors(t *testing.T) {
	cfg := &Config{
		Templates: map[string]TemplateConfig{"assistant": {}},
		Tasks:     map[string]TaskConfig{"brief": {Runtime: "persistent", Template: "assistant", Owner: "marketing"}},
	}
	_, err := cfg.ResolveTaskTarget("brief")
	if err == nil {
		t.Fatal("expected mismatch error")
	}
	for _, want := range []string{`"brief"`, `"marketing"`, `"assistant"`} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q should mention %s", err, want)
		}
	}
}

func TestResolveTaskTargetOneshotWithOwnerStillErrors(t *testing.T) {
	cfg := &Config{Tasks: map[string]TaskConfig{"o": {Runtime: "oneshot", Owner: "marketing"}}}
	if _, err := cfg.ResolveTaskTarget("o"); err == nil {
		t.Fatal("expected error for non-persistent task even with owner")
	}
}

func TestValidatePersistentOwnerTemplateMismatch(t *testing.T) {
	cfg := &Config{
		Templates: map[string]TemplateConfig{"assistant": {}},
		Tasks: map[string]TaskConfig{"promo": {
			Runtime: "persistent", Template: "assistant", Owner: "marketing",
			Schedule: "0 7 * * *", PromptFile: "p.md",
		}},
	}
	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected validation error")
	}
	for _, want := range []string{"promo", "marketing", "assistant"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q should mention %q", err, want)
		}
	}
}

func TestValidatePersistentOwnerSkipsChannelSubset(t *testing.T) {
	cfg := &Config{
		Tasks: map[string]TaskConfig{"promo": {
			Runtime: "persistent", Owner: "marketing",
			Schedule: "0 7 * * *", PromptFile: "p.md",
			Channels: []string{"plugin:c@d"}, DevChannels: []string{"plugin:e@f"},
		}},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("owner target must skip the channel subset check, got %v", err)
	}
}

func TestValidatePersistentRemoteOwnerRejected(t *testing.T) {
	cfg := &Config{
		Tasks: map[string]TaskConfig{"promo": {
			Runtime: "persistent", Owner: "bot@host",
			Schedule: "0 7 * * *", PromptFile: "p.md",
		}},
	}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "tasks.promo.owner") {
		t.Fatalf("expected remote owner rejection, got %v", err)
	}
}

func TestTaskOwnerTargetWarnings(t *testing.T) {
	owner := func(mut func(*TaskConfig)) TaskConfig {
		tc := TaskConfig{Runtime: "persistent", Owner: "marketing"}
		mut(&tc)
		return tc
	}
	tests := []struct {
		name string
		task TaskConfig
		want []string // substrings, one per expected warning, in order
	}{
		{"workspace", owner(func(t *TaskConfig) { t.Workspace = "/w" }), []string{"tasks.promo.workspace is ignored for targeting: owner agent marketing uses its own"}},
		{"model", owner(func(t *TaskConfig) { t.Model = "opus" }), []string{"tasks.promo.model is ignored for targeting"}},
		{"harness", owner(func(t *TaskConfig) { t.Harness = "codex" }), []string{"tasks.promo.harness is ignored for targeting"}},
		{"harness_options", owner(func(t *TaskConfig) { t.HarnessOptions = map[string]any{"a": 1} }), []string{"tasks.promo.harness_options is ignored for targeting"}},
		{"env", owner(func(t *TaskConfig) { t.Env = LiteralEnv(map[string]string{"K": "V"}) }), []string{"tasks.promo.env is ignored for targeting"}},
		{"environments", owner(func(t *TaskConfig) { t.Environments = []string{"x"} }), []string{"tasks.promo.environments is ignored for targeting"}},
		{"channels", owner(func(t *TaskConfig) { t.Channels = []string{"plugin:a@b"} }), []string{"tasks.promo.channels is not checked against owner agent marketing's plugins"}},
		{"dev_channels", owner(func(t *TaskConfig) { t.DevChannels = []string{"plugin:a@b"} }), []string{"tasks.promo.dev_channels is not checked against owner agent marketing's plugins"}},
		{"none set", owner(func(*TaskConfig) {}), nil},
		{"template task", TaskConfig{Runtime: "persistent", Template: "assistant", Workspace: "/w", Model: "opus"}, nil},
		{"implicit task", TaskConfig{Runtime: "persistent", Workspace: "/w", Model: "opus"}, nil},
		{"oneshot with owner", TaskConfig{Runtime: "oneshot", Owner: "marketing", Workspace: "/w", Model: "opus"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{Tasks: map[string]TaskConfig{"promo": tt.task}}
			got := cfg.TaskOwnerTargetWarnings()
			if len(got) != len(tt.want) {
				t.Fatalf("got %q, want %d warnings", got, len(tt.want))
			}
			for i, w := range tt.want {
				if !strings.Contains(got[i], w) {
					t.Fatalf("warning %d = %q, want %q", i, got[i], w)
				}
			}
		})
	}
}

func TestTaskOwnerTargetWarningsSorted(t *testing.T) {
	cfg := &Config{Tasks: map[string]TaskConfig{
		"zeta":  {Runtime: "persistent", Owner: "a", Model: "opus"},
		"alpha": {Runtime: "persistent", Owner: "a", Model: "opus", Workspace: "/w"},
	}}
	got := cfg.TaskOwnerTargetWarnings()
	if len(got) != 3 || !strings.HasPrefix(got[0], "tasks.alpha.") || !strings.HasPrefix(got[2], "tasks.zeta.") {
		t.Fatalf("got %q", got)
	}
}
