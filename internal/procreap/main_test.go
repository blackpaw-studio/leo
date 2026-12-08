package procreap

import (
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/testenv"
)

// helperEnv switches the test binary into a long-lived helper process for
// the real-process tests; its value is the behaviour ("sleep" or
// "ignore-term").
const helperEnv = "LEO_REAP_HELPER"

// TestMain points HOME at a temp dir so tests never touch the developer's
// real home (issue #203).
func TestMain(m *testing.M) {
	if mode := os.Getenv(helperEnv); mode != "" {
		runHelper(mode)
		return
	}
	os.Exit(testenv.Main(m))
}

// runHelper announces readiness on stdout, then idles until killed. The
// helper outlives a test only if the test fails to reap it, so it also
// gives up on its own.
func runHelper(mode string) {
	if mode == "ignore-term" {
		signal.Ignore(syscall.SIGTERM)
	}
	_, _ = os.Stdout.WriteString("ready\n")
	time.Sleep(2 * time.Minute)
}
