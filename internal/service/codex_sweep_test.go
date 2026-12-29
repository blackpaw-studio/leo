package service

import (
	"testing"

	"github.com/blackpaw-studio/leo/internal/codexapp"
)

func TestCodexSweepRemovesOnlyDeadLaunches(t *testing.T) {
	f := newCodexFixture(t, true, "")
	alive := f.newLaunch()
	f.wrap(alive, usedThread("t-1"))
	dead := f.newLaunch()
	if err := dead.WriteStatus(usedThread("t-2")); err != nil {
		t.Fatal(err)
	}
	earlier := f.sv.codexLaunches()
	// Started since: a direct launch holds no lock, and its session has yet to
	// read why.
	fresh := f.newLaunch()
	if err := fresh.WriteStatus(codexapp.Status{Mode: codexapp.ModeDirect, Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	f.sv.sweepCodexLaunches(testCtx(t), earlier)
	if status, err := fresh.ReadStatus(); err != nil || status.Mode != codexapp.ModeDirect {
		t.Errorf("the launch started since reads %+v, %v", status, err)
	}
	if status, err := alive.ReadStatus(); err != nil || status.Thread != "t-1" {
		t.Errorf("the surviving launch reads %+v, %v", status, err)
	}
	if conn, err := codexapp.Dial(testCtx(t), alive.Socket()); err != nil {
		t.Errorf("the surviving launch does not answer: %v", err)
	} else {
		_ = conn.Close()
	}
	if status, err := dead.ReadStatus(); err == nil {
		t.Errorf("the dead launch still reads %+v", status)
	}
}
