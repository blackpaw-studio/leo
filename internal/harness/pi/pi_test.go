package pi

import (
	"testing"

	"github.com/blackpaw-studio/leo/internal/harness"
)

func TestRegistered(t *testing.T) {
	h, err := harness.Get("pi")
	if err != nil {
		t.Fatalf("pi not registered: %v", err)
	}
	if h.Name() != "pi" || h.Binary() != "pi" || h.SupportsChannels() {
		t.Fatalf("name=%q binary=%q channels=%v", h.Name(), h.Binary(), h.SupportsChannels())
	}
	if !h.SupportsKind(harness.KindAgent) || !h.SupportsKind(harness.KindTask) || h.SupportsKind("other") {
		t.Fatal("SupportsKind wrong")
	}
}

func TestValidateEffort(t *testing.T) {
	for _, effort := range []string{"", "off", "minimal", "low", "medium", "high", "xhigh", "max"} {
		if err := (Pi{}).ValidateEffort(effort); err != nil {
			t.Errorf("%q rejected: %v", effort, err)
		}
	}
	for _, effort := range []string{"ultra", "HIGH", "high ", "none"} {
		if err := (Pi{}).ValidateEffort(effort); err == nil {
			t.Errorf("%q accepted", effort)
		}
	}
}

func TestValidateModelIsFormatOnly(t *testing.T) {
	for _, m := range []string{"", "anthropic/claude-sonnet-4-5", "openai/gpt-5", "bare-id"} {
		if err := (Pi{}).ValidateModel(m); err != nil {
			t.Errorf("%q rejected: %v", m, err)
		}
	}
	if err := (Pi{}).ValidateModel("has space"); err == nil {
		t.Error("whitespace model accepted")
	}
}

func TestSupportsReadOnlySandbox(t *testing.T) {
	if !harness.SupportsReadOnlySandbox(Pi{}) {
		t.Fatal("pi enforces read-only launches (tool allowlist, no extensions but MCP) and must say so")
	}
}
