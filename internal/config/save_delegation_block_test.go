package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newDelegation() *DelegationConfig {
	return &DelegationConfig{ActiveProfile: "p", Profiles: map[string]Profile{"p": {Roles: map[string]RoleTarget{}}}}
}

func TestAppendDelegationBlockAddsNewlineAndKeepsPrefix(t *testing.T) {
	src := "# c\nx-unknown: 1" // no trailing newline
	out, ok := appendDelegationBlock([]byte(src), newDelegation())
	if !ok || !strings.HasPrefix(string(out), src+"\ndelegation:\n") {
		t.Fatalf("ok=%v out=%q", ok, out)
	}
}

func TestAppendDelegationBlockRefusesWhenKeyAlreadyPresent(t *testing.T) {
	for _, src := range []string{"delegation:\n", "delegation: {}\n", "a: 1\ndelegation: null\n"} {
		if _, ok := appendDelegationBlock([]byte(src), newDelegation()); ok {
			t.Errorf("%q: must fall back instead of duplicating the key", src)
		}
	}
}

func TestSaveNewDelegationFallsBackToTypedSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leo.yaml")
	if err := os.WriteFile(path, []byte("delegation:\ndefaults:\n  model: sonnet\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Delegation = newDelegation()
	if err := SaveNewDelegation(path, cfg); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil || got.Delegation == nil || got.Delegation.ActiveProfile != "p" {
		t.Fatalf("delegation = %+v err=%v", got.Delegation, err)
	}
}
