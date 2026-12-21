package chat

import (
	"encoding/json"
	"testing"
)

func TestCanonicalToolInput(t *testing.T) {
	canon := func(tool, in string) string {
		t.Helper()
		got, err := CanonicalToolInput(tool, json.RawMessage(in))
		if err != nil {
			t.Fatalf("CanonicalToolInput(%s, %s): %v", tool, in, err)
		}
		return got
	}

	same := []struct{ name, a, b string }{
		{"key order", `{"command":"ls","timeout":5}`, `{"timeout":5,"command":"ls"}`},
		{"whitespace between tokens", `{"command":"ls"}`, "{ \"command\" :\n \"ls\" }"},
		{"number format", `{"timeout":5}`, `{"timeout":5.0}`},
		{"unescaped html", `{"command":"a<b&c"}`, `{"command":"a\u003cb\u0026c"}`},
	}
	for _, c := range same {
		if a, b := canon("Bash", c.a), canon("Bash", c.b); a != b {
			t.Errorf("%s: %q != %q", c.name, a, b)
		}
	}

	differ := []struct{ name, toolA, a, toolB, b string }{
		{"extra space in command", "Bash", `{"command":"git push"}`, "Bash", `{"command":"git  push"}`},
		{"different args", "Bash", `{"command":"git push origin main"}`, "Bash", `{"command":"git push origin dev"}`},
		{"sandbox flag is part of the key", "Bash", `{"command":"ls"}`, "Bash", `{"command":"ls","dangerouslyDisableSandbox":true}`},
		{"background flag is part of the key", "Bash", `{"command":"ls"}`, "Bash", `{"command":"ls","run_in_background":true}`},
		{"timeout is part of the key", "Bash", `{"command":"ls"}`, "Bash", `{"command":"ls","timeout":9}`},
		{"description is kept for other tools", "Write", `{"file_path":"/a","description":"x"}`, "Write", `{"file_path":"/a","description":"y"}`},
	}
	for _, c := range differ {
		if a, b := canon(c.toolA, c.a), canon(c.toolB, c.b); a == b {
			t.Errorf("%s: both canonicalise to %q", c.name, a)
		}
	}

	if a, b := canon("Bash", `{"command":"ls","description":"list"}`), canon("Bash", `{"command":"ls"}`); a != b {
		t.Errorf("Bash description must not be part of the key: %q != %q", a, b)
	}
	if got := canon("Bash", `{"timeout":5,"command":"ls"}`); got != `{"command":"ls","timeout":5}` {
		t.Errorf("canonical form = %s", got)
	}
}

func TestCanonicalToolInput_RejectsNonObjects(t *testing.T) {
	for _, in := range []string{``, `null`, `[1]`, `"x"`, `{`} {
		if got, err := CanonicalToolInput("Bash", json.RawMessage(in)); err == nil {
			t.Errorf("CanonicalToolInput(%q) = %q, want error", in, got)
		}
	}
}
