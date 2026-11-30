package antigravity

import "testing"

func TestValidateEffort(t *testing.T) {
	for _, effort := range []string{"", "low", "medium", "high", "xhigh", "max"} {
		if err := (Antigravity{}).ValidateEffort(effort); err != nil {
			t.Errorf("%q rejected: %v", effort, err)
		}
	}
	for _, effort := range []string{"minimal", "HIGH", "high ", "ultra"} {
		if err := (Antigravity{}).ValidateEffort(effort); err == nil {
			t.Errorf("%q accepted", effort)
		}
	}
}

func TestValidateModelIsFormatOnly(t *testing.T) {
	for _, m := range []string{"", "gemini-3.1-pro-low", "anything-new"} {
		if err := (Antigravity{}).ValidateModel(m); err != nil {
			t.Errorf("%q rejected: %v", m, err)
		}
	}
	if err := (Antigravity{}).ValidateModel("has space"); err == nil {
		t.Error("whitespace model accepted")
	}
}

func TestIdentity(t *testing.T) {
	a := Antigravity{}
	if a.Name() != "antigravity" || a.Binary() != "agy" || a.SupportsChannels() {
		t.Fatalf("name=%q binary=%q channels=%v", a.Name(), a.Binary(), a.SupportsChannels())
	}
	if !a.SupportsKind("agent") || !a.SupportsKind("task") || a.SupportsKind("other") {
		t.Fatal("SupportsKind wrong")
	}
}
