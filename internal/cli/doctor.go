package cli

import (
	"context"
	"errors"
	"strings"
	"syscall"

	"github.com/blackpaw-studio/leo/internal/daemon"
	"github.com/blackpaw-studio/leo/internal/service"
	"github.com/blackpaw-studio/leo/internal/tmux"
	"github.com/spf13/cobra"
)

// checkServiceDriftFn reports OS-service drift for a leo home: the
// autostart registration (launchd job / systemd unit) is loaded and
// running right now, but its backing file has vanished from disk, so it
// will NOT survive the next logout/reboot. A seam so tests can drive
// every branch without a real launchd/systemd.
var checkServiceDriftFn = service.DriftDetected

// checkLegacyLabelCollisionFn reports whether a legacy, pre-home-scoping
// autostart registration (the shared base label/unit name every install
// used before this change) is already serving this same home from a
// non-default install path — see service.LegacyBaseLabelCollision. A
// seam so tests can drive it without a real launchd/systemd.
var checkLegacyLabelCollisionFn = service.LegacyBaseLabelCollision

// checkLocalNetworkFn and reportTmuxTreeFn are seams over the two
// network-touching steps runDoctor otherwise performs unconditionally
// (a live TCP dial, and — with --trigger — mDNS multicast sends that can
// raise the macOS consent dialog). Neither belongs in a unit test; a
// smoke test stubs both to prove runDoctor still wires up
// reportServiceHealth without paying for a real network probe.
var (
	checkLocalNetworkFn = checkLocalNetwork
	reportTmuxTreeFn    = reportTmuxTree
	// bridgeDoctorDepsFn supplies reportBridge's claude probe and daemon
	// calls; the smoke test stubs it.
	bridgeDoctorDepsFn = defaultBridgeDoctorDeps
)

// LocalNetworkStatus is the structured result of the macOS Local Network
// privacy check performed by checkLocalNetwork. It's shared by the
// darwin and non-darwin implementations so `leo doctor` can render a
// consistent report regardless of platform.
type LocalNetworkStatus struct {
	// State is one of "granted", "denied", "undetermined", or "n/a" (non-macOS).
	State string
	// Detail is a short human-readable explanation of how State was derived.
	Detail string
	// Triggered reports whether the consent-raising probe (mDNS multicast
	// send + group join) was attempted.
	Triggered bool
	// ProbeResult carries the raw dial/error text from the connectivity
	// probe, useful for debugging a misclassification.
	ProbeResult string
	// TreeState is the verdict from probing inside leo's tmux server with a
	// third-party binary — the path agents actually use. Empty when no verdict
	// was reachable (no server, no probe binary), in which case TreeProbe says
	// why. This, not ProbeResult, is what State reflects when both disagree.
	TreeState string
	// TreeProbe carries the in-tree probe's raw output or the reason no
	// verdict was reached.
	TreeProbe string
	// TreeBinary is the absolute path of the third-party binary used in-tree.
	TreeBinary string
}

const doctorLong = `Run local health checks, including macOS Local Network privacy diagnosis.

Under Leo's daemon, third-party binaries spawned in a background tmux
session can be silently denied macOS "Local Network" access — connections
to other devices on the LAN fail with EHOSTUNREACH even though the same
binary works fine from Terminal. leo doctor deliberately performs a
local-network operation (per Apple TN3179) so that, when run interactively
as the signed leo binary, macOS surfaces the one-time Allow/Deny dialog
attributed to leo. It then reports a best-effort granted/denied/undetermined
verdict.

Two probes run, and the distinction matters. The first dials from leo's own
process, which always holds leo's own grant and therefore cannot detect a
degraded agent environment. The second runs a third-party binary (node or
python3) inside leo's tmux server — the same process context agent panes get
— and it is that verdict leo reports. An in-tree denial while leo's own dial
succeeds means the tmux server's Local Network attribution has lapsed and
agents are cut off from the LAN.`

func newDoctorCmd() *cobra.Command {
	var probeHost string
	var trigger bool

	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Diagnose local network and daemon health",
		Long:  doctorLong,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDoctor(probeHost, trigger)
		},
	}

	cmd.Flags().StringVar(&probeHost, "probe-host", "", "explicit LAN endpoint (host:port) to test connectivity against")
	cmd.Flags().BoolVar(&trigger, "trigger", true, "attempt to trigger the macOS Local Network consent dialog")

	return cmd
}

func runDoctor(probeHost string, trigger bool) error {
	cfg, err := loadConfig()
	if err != nil {
		warn.Printf("Config: %s\n", err)
	} else {
		reportServiceHealth(cfg.HomePath)
		reportManaged(cfg)
		reportBridge(context.Background(), cfg.HomePath, bridgeDoctorDepsFn())
		reportGuardSeat(cfg)
		reportChatVoice(cfg.ChatWhisperModel(), defaultChatLookPath)
		if cfg.UsesHarness("antigravity") {
			reportAntigravity(context.Background(), defaultAgyDoctorDeps())
		}
		if cfg.UsesHarness("pi") {
			reportPi(context.Background(), defaultPiDoctorDeps())
		}
	}

	status := checkLocalNetworkFn(probeHost, trigger)

	switch status.State {
	case "granted":
		success.Printf("Local Network:  %s\n", status.State)
	case "denied", treeDeniedState:
		warn.Printf("Local Network:  %s\n", status.State)
	default:
		info.Printf("Local Network:  %s\n", status.State)
	}
	if status.Detail != "" {
		info.Printf("  Detail:       %s\n", status.Detail)
	}
	if status.ProbeResult != "" {
		info.Printf("  Probe (leo):  %s\n", status.ProbeResult)
	}
	if status.TreeProbe != "" {
		treeLabel := status.TreeState
		if treeLabel == "" {
			treeLabel = "no verdict"
		}
		info.Printf("  Probe (tmux): %s — %s\n", treeLabel, status.TreeProbe)
	}
	if status.TreeBinary != "" {
		info.Printf("  Probe binary: %s\n", status.TreeBinary)
	}
	info.Printf("  Triggered:    %v\n", status.Triggered)

	tree := reportTmuxTreeFn()
	info.Printf("tmux tree:      %s\n", tree.Line)

	if status.State == treeDeniedState {
		warn.Println("\nAgents cannot reach the LAN even though leo itself can: the tmux server's")
		warn.Println("Local Network attribution has lapsed. Note that 'leo service restart' does")
		warn.Println("NOT fix this — the tmux server survives a daemon restart by design.")
		warn.Println("Repair it with 'leo service reparent' (terminates live agent sessions).")
	}

	return nil
}

// reportServiceHealth prints the daemon-running line plus the two
// autostart-registration checks (drift, legacy label collision) for
// home. Split out of runDoctor so it's independently testable without
// triggering runDoctor's real network probing (checkLocalNetwork does a
// live TCP dial and, with --trigger, mDNS multicast sends that can raise
// the macOS consent dialog — neither belongs in a unit test).
func reportServiceHealth(home string) {
	if daemon.IsRunning(home) {
		success.Println("Daemon:         running")
	} else {
		info.Println("Daemon:         not running")
	}

	// Only surface autostart drift as a problem; a healthy result stays
	// silent so this check doesn't add noise on the common path.
	if drifted, detail := checkServiceDriftFn(home); drifted {
		warn.Println("Autostart:      drift detected")
		warn.Printf("  %s\n", detail)
		warn.Println("  Fix: reinstall with 'leo service start --daemon'")
	}

	// A legacy pre-scoping registration is a distinct problem from drift:
	// it means TWO registrations may now be supervising this home. Report
	// it; never remediate it automatically here.
	if collided, detail := checkLegacyLabelCollisionFn(home); collided {
		warn.Println("Autostart:      legacy registration collision")
		warn.Printf("  %s\n", detail)
	}
}

// reportTmuxTree summarizes who owns leo's tmux server, tolerating a missing
// tmux binary — doctor's job is to explain, not to abort.
func reportTmuxTree() tmuxTreeReport {
	tmuxPath, err := resolveTmux()
	if err != nil {
		return tmuxTreeReport{Line: err.Error()}
	}
	own, ownErr := tmux.ServerOwnership(tmuxPath)
	return describeTmuxTree(own, ownErr)
}

// classifyDial maps the outcome of a TCP dial attempt against a known
// on-subnet LAN host to a Local Network privacy verdict.
//
//   - EHOSTUNREACH ("no route to host") means the OS blocked the packet
//     before it left the machine — the classic denied signature.
//   - A successful connect, or a "connection refused" (ECONNREFUSED,
//     meaning the packet reached the host and was rejected there), means
//     the packet left the machine — granted.
//   - Anything else (timeout, DNS failure, etc.) is inconclusive.
func classifyDial(err error, connected bool) string {
	if connected || err == nil {
		return "granted"
	}

	if errors.Is(err, syscall.EHOSTUNREACH) || strings.Contains(err.Error(), "no route to host") {
		return "denied"
	}

	if errors.Is(err, syscall.ECONNREFUSED) || strings.Contains(err.Error(), "connection refused") {
		return "granted"
	}

	return "undetermined"
}
