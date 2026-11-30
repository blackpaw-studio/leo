package harness

import (
	"errors"
	"testing"
)

type preparingHarness struct {
	fakeHarness
	gotEnv map[string]string
	gotBin string
	err    error
}

func (p *preparingHarness) PrepareHeadless(env map[string]string, leoBin string) error {
	p.gotEnv, p.gotBin = env, leoBin
	return p.err
}

func TestPrepareHeadless(t *testing.T) {
	if err := PrepareHeadless(fakeHarness{name: "plain"}, nil, "/bin/leo"); err != nil {
		t.Fatalf("a harness without headless setup must be a no-op, got %v", err)
	}

	p := &preparingHarness{fakeHarness: fakeHarness{name: "agy"}}
	if err := PrepareHeadless(p, map[string]string{"HOME": "/h"}, "/bin/leo"); err != nil {
		t.Fatal(err)
	}
	if p.gotEnv["HOME"] != "/h" || p.gotBin != "/bin/leo" {
		t.Fatalf("prepared with env %v bin %q", p.gotEnv, p.gotBin)
	}

	p.err = errors.New("plugin install failed")
	if err := PrepareHeadless(p, nil, "/bin/leo"); !errors.Is(err, p.err) {
		t.Fatalf("setup failure must surface, got %v", err)
	}
}
