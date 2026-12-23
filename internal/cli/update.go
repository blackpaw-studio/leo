package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/daemon"
	"github.com/blackpaw-studio/leo/internal/prompt"
	"github.com/blackpaw-studio/leo/internal/update"
	"github.com/spf13/cobra"
)

// allowUnsignedFromEnv returns true when LEO_ALLOW_UNSIGNED_RELEASE is
// set to a truthy value (1, true, yes, on, …). Unset, empty, or
// falsey values (0, false, no, off) all return false. Using ParseBool
// avoids the previous "any non-empty value enables fallback" footgun
// where LEO_ALLOW_UNSIGNED_RELEASE=false was interpreted as "enable
// fallback".
func allowUnsignedFromEnv() bool {
	raw := os.Getenv(update.UnsignedReleaseEnv)
	if raw == "" {
		return false
	}
	// strconv.ParseBool accepts 1/t/T/true/TRUE/True/0/f/F/false/FALSE/False.
	// Extend to the other common "truthy/falsy" words explicitly so
	// users typing yes/on/no/off aren't surprised.
	if v, err := strconv.ParseBool(raw); err == nil {
		return v
	}
	switch raw {
	case "yes", "YES", "Yes", "on", "ON", "On":
		return true
	case "no", "NO", "No", "off", "OFF", "Off":
		return false
	}
	// Unrecognised values fall through to strict-mode default: a typo
	// should not silently disable signature verification.
	return false
}

// errManagedUpdate is returned instead of any self-update when Leo.app owns
// the binary: the app updates itself and replaces leo in lockstep.
var errManagedUpdate = errors.New("leo is managed by Leo.app; update the app (Leo ▸ Check for Updates)")

// packageManagerInstall is a seam over update.PackageManagerInstall.
var packageManagerInstall = update.PackageManagerInstall

// refuseManagedUpdate returns errManagedUpdate when a valid managed marker
// exists, or when the running binary sits inside an app bundle (replacing it
// would break the app's signature, even with a broken marker).
func refuseManagedUpdate() error {
	cfg, err := loadConfig()
	if err != nil {
		// A missing or invalid leo.yaml must not hide the marker.
		cfg = &config.Config{HomePath: config.DefaultHome()}
	}
	if cfg.HomePath != "" && managedState(cfg).Managed {
		return errManagedUpdate
	}
	if mgr, _ := packageManagerInstall(); mgr == update.PackageManagerLeoApp {
		return errManagedUpdate
	}
	return nil
}

func newUpdateCmd() *cobra.Command {
	var checkOnly bool
	var allowUnsigned bool
	var prNumber int
	var pinnedVersion string
	var unstable bool
	var gopts gracefulOptions

	cmd := &cobra.Command{
		Use:   "update",
		Short: "Update the leo binary",
		Long: "Download the latest leo release and replace the running binary.\n\n" +
			"Workspace templates (CLAUDE.md, skills/*.md) re-sync automatically\n" +
			"whenever the service starts — restart the daemon after updating to\n" +
			"pick up any template changes.\n\n" +
			"Pass --pr <n> to install the most recent successful PR build\n" +
			"(uploaded by the prerelease workflow), or --version pr-<n>-<sha>\n" +
			"to pin to an exact PR build. Pass --unstable to install the most\n" +
			"recent passing build of main, or --version main-<sha> to pin to an\n" +
			"exact main build. All of these need a GitHub token; the command\n" +
			"checks $LEO_GITHUB_TOKEN, then $GH_TOKEN, then $GITHUB_TOKEN,\n" +
			"and finally falls back to the gh CLI (`gh auth token`).",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := refuseManagedUpdate(); err != nil {
				return err
			}
			selected := 0
			for _, name := range []string{"pr", "unstable", "version"} {
				if cmd.Flags().Changed(name) {
					selected++
				}
			}
			if selected > 1 {
				return fmt.Errorf("--pr, --unstable, and --version are mutually exclusive")
			}
			if err := gopts.validate(); err != nil {
				return err
			}
			if prNumber > 0 {
				return runPrereleaseUpdateByPR(prNumber, allowUnsigned, gopts)
			}
			if unstable {
				return runUnstableUpdate(allowUnsigned, gopts)
			}
			if update.IsPrereleaseVersion(pinnedVersion) {
				return runPrereleaseUpdateByVersion(pinnedVersion, allowUnsigned, gopts)
			}
			if update.IsMainVersion(pinnedVersion) {
				return runUnstableUpdateByVersion(pinnedVersion, allowUnsigned, gopts)
			}
			if pinnedVersion != "" {
				return fmt.Errorf("--version currently supports prerelease tags only (pr-<n>-<sha> or main-<sha>); to install a tagged release, omit --version and let leo find the latest")
			}

			info.Println("Checking for updates...")

			latest, err := update.CheckLatestVersion()
			if err != nil {
				return fmt.Errorf("checking for updates: %w", err)
			}

			mgr, mgrPath := update.PackageManagerInstall()
			hasUpdate := update.IsNewer(Version, latest)

			// Cases are ordered by priority: up-to-date short-circuits, then
			// --check stays a silent probe regardless of install method, then
			// Homebrew-owned installs delegate to brew, then self-update.
			switch {
			case !hasUpdate:
				if checkOnly {
					success.Printf("Already up to date (%s)\n", Version)
					return nil
				}
				success.Printf("Binary up to date (%s)\n", Version)
				return nil

			case checkOnly:
				info.Printf("Update available: %s → %s\n", Version, latest)
				return nil

			case mgr == update.PackageManagerHomebrew:
				warn.Printf("leo is installed via Homebrew (%s).\n", mgrPath)
				warn.Printf("Update available: %s → %s\n", Version, latest)
				warn.Println("Upgrade with:")
				warn.Println("  brew upgrade blackpaw-studio/tap/leo")
				warn.Println("  leo service restart    # reload the daemon and sync workspace files")
				return nil

			case mgr == update.PackageManagerHomebrewCask:
				warn.Printf("leo is installed via Homebrew (%s).\n", mgrPath)
				warn.Printf("Update available: %s → %s\n", Version, latest)
				warn.Println("Upgrade with:")
				warn.Println("  brew upgrade --cask blackpaw-studio/tap/leo")
				warn.Println("  leo service restart    # reload the daemon and sync workspace files")
				return nil

			default:
				info.Printf("Downloading leo %s...\n", latest)
				opts := update.UpdateOptions{
					// Allow fallback when the flag is passed explicitly OR when
					// the env var is set to a truthy value — both are equivalent
					// escape hatches for the rollout window where old releases
					// have no sig.
					AllowUnsigned: allowUnsigned || allowUnsignedFromEnv(),
					Warn: func(format string, args ...any) {
						warn.Printf(format+"\n", args...)
					},
				}
				path, err := update.DownloadAndReplaceWithOptions(latest, opts)
				if err != nil {
					return fmt.Errorf("updating binary: %w", err)
				}
				success.Printf("Updated %s to %s\n", path, latest)
			}

			// Offer to restart the daemon so the new binary takes effect —
			// the restart also re-syncs workspace templates.
			return maybeRestartDaemon(gopts)
		},
	}

	cmd.Flags().BoolVar(&checkOnly, "check", false,
		"check if an update is available without installing")
	cmd.Flags().BoolVar(&allowUnsigned, "allow-unsigned", false,
		"permit updating from a release without a cosign signature (SHA-256 only)")
	cmd.Flags().IntVar(&prNumber, "pr", 0,
		"install the most recent successful PR build (requires a GitHub token)")
	cmd.Flags().BoolVar(&unstable, "unstable", false,
		"install the most recent passing main build (requires a GitHub token)")
	cmd.Flags().StringVar(&pinnedVersion, "version", "",
		"pin to a specific version, e.g. --version pr-42-a1b2c3d or --version main-a1b2c3d")
	// Advertise the env-var equivalent without cluttering --help.
	_ = cmd.Flags().MarkHidden("allow-unsigned")
	addGracefulFlags(cmd, &gopts)

	return cmd
}

// runPrereleaseUpdateByPR resolves the latest passing prerelease run on
// the given PR, then verifies + installs its artifact. Shared restart
// prompt at the end mirrors the stable path.
func runPrereleaseUpdateByPR(prNumber int, allowUnsigned bool, gopts gracefulOptions) error {
	opts := prereleaseOptions(allowUnsigned)
	info.Printf("Installing latest prerelease build for PR #%d...\n", prNumber)
	path, version, err := update.DownloadAndReplacePR(context.Background(), prNumber, opts)
	if err != nil {
		return fmt.Errorf("installing PR #%d build: %w", prNumber, err)
	}
	success.Printf("Updated %s to %s\n", path, version)
	return maybeRestartDaemon(gopts)
}

// runPrereleaseUpdateByVersion installs a specific pr-<n>-<sha> build.
func runPrereleaseUpdateByVersion(version string, allowUnsigned bool, gopts gracefulOptions) error {
	opts := prereleaseOptions(allowUnsigned)
	info.Printf("Installing prerelease build %s...\n", version)
	path, installedVersion, err := update.DownloadAndReplacePRVersion(context.Background(), version, opts)
	if err != nil {
		return fmt.Errorf("installing %s: %w", version, err)
	}
	success.Printf("Updated %s to %s\n", path, installedVersion)
	return maybeRestartDaemon(gopts)
}

// runUnstableUpdate installs the latest passing main build.
func runUnstableUpdate(allowUnsigned bool, gopts gracefulOptions) error {
	opts := prereleaseOptions(allowUnsigned)
	info.Println("Installing latest main build...")
	path, version, err := update.DownloadAndReplaceMain(context.Background(), opts)
	if err != nil {
		return fmt.Errorf("installing main build: %w", err)
	}
	success.Printf("Updated %s to %s\n", path, version)
	return maybeRestartDaemon(gopts)
}

// runUnstableUpdateByVersion installs a specific main-<sha> build.
func runUnstableUpdateByVersion(version string, allowUnsigned bool, gopts gracefulOptions) error {
	opts := prereleaseOptions(allowUnsigned)
	info.Printf("Installing main build %s...\n", version)
	path, installedVersion, err := update.DownloadAndReplaceMainVersion(context.Background(), version, opts)
	if err != nil {
		return fmt.Errorf("installing %s: %w", version, err)
	}
	success.Printf("Updated %s to %s\n", path, installedVersion)
	return maybeRestartDaemon(gopts)
}

func prereleaseOptions(allowUnsigned bool) update.PrereleaseOptions {
	return update.PrereleaseOptions{
		AllowUnsigned: allowUnsigned || allowUnsignedFromEnv(),
		Warn: func(format string, args ...any) {
			warn.Printf(format+"\n", args...)
		},
	}
}

// maybeRestartDaemon offers to bounce the daemon after a binary swap so
// the new binary actually serves new requests. Same prompt the stable
// update path uses — factored out so both paths stay in sync. The restart
// itself goes through gracefulRestart, so busy agents can pause first.
func maybeRestartDaemon(gopts gracefulOptions) error {
	cfg, err := loadConfig()
	if err != nil || cfg.IsClientOnly() {
		return nil
	}
	if !daemon.IsRunning(cfg.HomePath) {
		return nil
	}
	// One reader for every prompt in this flow, so input one of them
	// buffered is not lost to the next.
	in := bufio.NewReader(os.Stdin)
	confirm := func() bool {
		return prompt.YesNo(in, "\nDaemon is running. Restart it now?", true)
	}
	if !restartConsent(gopts, prompt.IsInteractive(), confirm) {
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	deps := newGracefulDeps(cfg)
	deps.ask = newStdinAsker(in, os.Stdout)
	err = gracefulRestart(ctx, gopts, deps)
	// Release the signals now, so Ctrl-C ends the command at the next prompt.
	stop()
	if errors.Is(err, errDaemonNotReady) {
		success.Println("Daemon restarted")
		warn.Printf("Could not check agents for pending changes: %v\n", err)
		return nil
	}
	if err != nil {
		return err
	}
	success.Println("Daemon restarted")

	// Only now, with the new binary serving, is it worth asking which agents
	// are still running the old wiring: restoring the daemon respawns agents
	// from their stored args/env, so "daemon restarted" does not mean the
	// update reached them. The drift check itself runs inside the daemon, so
	// asking a pre-restart daemon would answer with the old binary's logic.
	maybeRestartStaleAgents(context.Background(), cfg.HomePath, in)
	return nil
}

// restartConsent asks whether to restart the daemon after an update.
// Without a terminal there is nobody to answer, and the empty read would
// silently accept the "yes" default — restarting the daemon out from under
// an unattended update — so only an explicit --graceful or --no-graceful
// counts as consent there.
func restartConsent(gopts gracefulOptions, interactive bool, confirm func() bool) bool {
	if interactive {
		return confirm()
	}
	if gopts.explicit() {
		return true
	}
	info.Println("\nDaemon is still running the previous binary. Restart it when ready with: leo service restart")
	return false
}
