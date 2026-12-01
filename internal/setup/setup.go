package setup

import (
	"bufio"
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/blackpaw-studio/leo/internal/config"
	claudeharness "github.com/blackpaw-studio/leo/internal/harness/claude"
	"github.com/blackpaw-studio/leo/internal/prereq"
	"github.com/blackpaw-studio/leo/internal/prompt"
	"github.com/blackpaw-studio/leo/internal/service"
	"github.com/blackpaw-studio/leo/internal/templates"
	"github.com/blackpaw-studio/leo/internal/tmux"
)

var (
	userHomeDirFn = os.UserHomeDir
	checkClaudeFn = func() prereq.BinaryResult {
		return prereq.CheckBinary(claudeharness.Claude{}.Binary())
	}
	tmuxVersionFn  = prereq.TmuxVersionAt
	daemonStatusFn = service.DaemonStatus
	newReaderFn    = prompt.NewReader
	sshExecFn      = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, name, args...)
	}
)

// Options injects what the wizard cannot discover on its own.
type Options struct {
	// ResolveTmux finds the tmux binary leo will run (a managed install's
	// bundled copy, else a lookup). Nil means tmux.Locate.
	ResolveTmux func() (string, error)
}

func (o Options) resolveTmux() (string, error) {
	if o.ResolveTmux != nil {
		return o.ResolveTmux()
	}
	return tmux.Locate()
}

// Run executes the interactive setup wizard with its own banner.
func Run(opts Options) error {
	reader := newReaderFn()

	fmt.Println()
	prompt.Bold.Println("  Leo Setup Wizard")
	fmt.Println()

	return RunInteractive(reader, opts)
}

// RunInteractive executes the setup wizard using the given reader, without printing a banner.
// This allows the onboard command to call it after its own welcome screen.
func RunInteractive(reader *bufio.Reader, opts Options) error {
	home, err := userHomeDirFn()
	if err != nil {
		return fmt.Errorf("determining home directory: %w", err)
	}

	existing, defaultHome := findExistingConfig(home)
	if existing != nil {
		prompt.Info.Printf("  Found existing config at %s/leo.yaml\n\n", existing.HomePath)
	}

	if promptSetupMode(reader, existing) {
		return runClientSetup(reader, defaultHome, existing)
	}

	if err := checkPrerequisites(opts.resolveTmux); err != nil {
		return err
	}

	workspace := promptWorkspace(reader, existing, filepath.Join(defaultHome, "workspace"))

	// Derive the leo home from the workspace (workspace is <home>/workspace)
	leoHome := filepath.Dir(workspace)

	if err := checkWorkspaceWritable(workspace); err != nil {
		return err
	}

	userName, role, about, preferences, timezone := promptUserProfileIfNeeded(reader, workspace)

	cfg := buildConfig(workspace, existing)
	cfg.HomePath = leoHome

	// Summary
	prompt.Bold.Println("\nConfiguration Summary")
	fmt.Printf("  Leo home:  %s\n", leoHome)
	fmt.Printf("  Workspace: %s\n", workspace)
	if userName != "" {
		fmt.Printf("  User:      %s\n", userName)
	}
	fmt.Printf("  Templates: %d\n", len(cfg.Templates))
	fmt.Printf("  Tasks:     %d\n", len(cfg.Tasks))
	fmt.Println()

	if !prompt.YesNo(reader, "Proceed with setup?", true) {
		return fmt.Errorf("setup cancelled")
	}

	prompt.Bold.Println("\nCreating workspace...")
	scaffoldOpts := scaffoldOptions{
		workspace: workspace, home: home, leoHome: leoHome, cfg: cfg,
		userPath: filepath.Join(workspace, "USER.md"),
		userName: userName, role: role, about: about,
		preferences: preferences, timezone: timezone,
	}
	if err := scaffoldWorkspace(scaffoldOpts); err != nil {
		return err
	}

	cfgPath := filepath.Join(leoHome, "leo.yaml")
	promptDaemonInstall(reader, leoHome, cfgPath)

	prompt.Bold.Printf("\nSetup complete! Leo home: %s\n", leoHome)
	fmt.Println()
	fmt.Println("To surface messages via a Claude Code channel plugin (Telegram, Slack, webhook,")
	fmt.Println("etc.), install the plugin separately and add its ID to your assistant's channels:")
	fmt.Println()
	fmt.Println("  claude plugin install telegram@claude-plugins-official")
	fmt.Println("  # then edit leo.yaml → templates.assistant.channels:")
	fmt.Println("  #   - plugin:telegram@claude-plugins-official")
	fmt.Println()
	fmt.Println("Next steps:")
	fmt.Printf("  leo agent spawn assistant assistant --name assistant   # Start the assistant agent\n")
	fmt.Printf("  leo task list                         # View configured tasks\n")

	return nil
}

func promptWorkspace(reader *bufio.Reader, existing *config.Config, defaultWorkspace string) string {
	wsDefault := defaultWorkspace
	if existing != nil {
		wsDefault = existing.DefaultWorkspace()
	}
	workspace := prompt.Prompt(reader, "Workspace directory", wsDefault)
	workspace = prompt.ExpandHome(workspace)
	if absPath, err := filepath.Abs(workspace); err == nil {
		workspace = absPath
	}
	return workspace
}

func promptUserProfileIfNeeded(reader *bufio.Reader, workspace string) (userName, role, about, preferences, timezone string) {
	userPath := filepath.Join(workspace, "USER.md")

	var defaults templates.UserProfileData
	if _, err := os.Stat(userPath); err == nil {
		defaults = parseUserProfile(userPath)
		label := defaults.UserName
		if label == "" {
			label = "custom format — will be preserved"
		}
		prompt.Info.Printf("  USER.md exists: %s (%s)\n", userPath, label)
		if !prompt.YesNo(reader, "  Update user profile?", false) {
			// Return empty strings as a sentinel so the existing file is left untouched.
			return "", "", "", "", ""
		}
	}

	userName, role, about, preferences, timezone = promptUserProfile(reader, defaults)

	if timezone == "" {
		timezone = "America/New_York"
	}
	return
}

// parseUserProfile reads an existing USER.md and extracts field values.
func parseUserProfile(path string) templates.UserProfileData {
	data, err := os.ReadFile(path)
	if err != nil {
		return templates.UserProfileData{}
	}

	var result templates.UserProfileData
	lines := strings.Split(string(data), "\n")
	var currentField string
	for _, line := range lines {
		switch strings.TrimSpace(line) {
		case "## Name":
			currentField = "name"
		case "## Role":
			currentField = "role"
		case "## About":
			currentField = "about"
		case "## Preferences":
			currentField = "preferences"
		case "## Timezone":
			currentField = "timezone"
		case "# User Profile", "":
			continue
		default:
			val := strings.TrimSpace(line)
			switch currentField {
			case "name":
				result.UserName = val
			case "role":
				result.Role = val
			case "about":
				result.About = val
			case "preferences":
				result.Preferences = val
			case "timezone":
				result.Timezone = val
			}
			currentField = ""
		}
	}
	return result
}

// DefaultConfig is the config a fresh install starts from, without prompting:
// what the wizard writes when nothing exists yet, rooted at leoHome, plus the
// web listener enabled on loopback. Only the managed first start uses it.
func DefaultConfig(leoHome string) *config.Config {
	cfg := buildConfig(filepath.Join(leoHome, "workspace"), nil)
	cfg.HomePath = leoHome
	// Agents' leo_* MCP tools and hooks reach the daemon over the web
	// listener, so a fresh managed config must have it on. Loopback only.
	cfg.Web = config.WebConfig{Enabled: true, Bind: "127.0.0.1"}
	return cfg
}

func buildConfig(workspace string, existing *config.Config) *config.Config {
	if existing != nil {
		return rebuildConfig(workspace, existing)
	}
	return &config.Config{
		Defaults: config.DefaultsConfig{
			Model:    config.DefaultModel,
			MaxTurns: config.DefaultMaxTurns,
		},
		Templates: map[string]config.TemplateConfig{"assistant": defaultAssistant(workspace)},
		Tasks:     make(map[string]config.TaskConfig),
	}
}

// rebuildConfig is a re-run over an existing config: all of it is kept,
// including every section setup does not ask about and what Load recorded
// (the shared templates file, the follow layer, the file it came from, so
// Save patches that file), and the default assistant is added only when
// missing. The maps setup may add to are copied, so existing is not changed.
func rebuildConfig(workspace string, existing *config.Config) *config.Config {
	cfg := *existing
	cfg.Client.Hosts = maps.Clone(existing.Client.Hosts)
	cfg.Templates = maps.Clone(existing.Templates)
	if cfg.Templates == nil {
		cfg.Templates = map[string]config.TemplateConfig{}
	}
	if _, ok := cfg.Templates["assistant"]; !ok {
		cfg.Templates["assistant"] = defaultAssistant(workspace)
	}
	cfg.Tasks = maps.Clone(existing.Tasks)
	if cfg.Tasks == nil {
		cfg.Tasks = make(map[string]config.TaskConfig)
	}
	return &cfg
}

// defaultAssistant is the template a fresh install starts with.
func defaultAssistant(workspace string) config.TemplateConfig {
	return config.TemplateConfig{
		Workspace:      workspace,
		HarnessOptions: map[string]any{"remote_control": true},
	}
}

// promptDaemonInstall offers to install/reinstall the OS-level autostart
// service. leoHome is the leo home directory (~/.leo or an override),
// not the workspace subdirectory — it now also drives OS-service
// identity (launchd label / systemd unit name), so the name matters.
func promptDaemonInstall(reader *bufio.Reader, leoHome, cfgPath string) {
	fmt.Println()
	if skipManaged(leoHome) {
		return
	}
	daemonStatus, daemonErr := daemonStatusFn(leoHome)
	if daemonErr != nil {
		prompt.Warn.Printf("  Could not check daemon status: %v\n", daemonErr)
	}
	if daemonStatus == "not installed" || daemonErr != nil {
		if prompt.YesNo(reader, "Install chat daemon (runs on login)?", true) {
			fmt.Println("  Installing chat daemon...")
			installDaemon(leoHome, cfgPath)
		}
	} else {
		prompt.Info.Printf("  Chat daemon: %s\n", daemonStatus)
		if prompt.YesNo(reader, "  Reinstall chat daemon?", false) {
			fmt.Println("  Installing chat daemon...")
			installDaemon(leoHome, cfgPath)
		}
	}
}

func checkPrerequisites(resolveTmux func() (string, error)) error {
	prompt.Bold.Println("Checking prerequisites...")
	fmt.Println()

	claude := checkClaudeFn()
	if !claude.OK {
		prompt.Err.Println("    claude CLI    ✗ not found")
		fmt.Println()
		fmt.Println("  Claude Code CLI is required. Install it:")
		fmt.Println()
		fmt.Println("    brew install claude-code")
		fmt.Println("    — or —")
		fmt.Println("    npm install -g @anthropic-ai/claude-code")
		fmt.Println()
		fmt.Println("  Then run 'leo setup' again.")
		return fmt.Errorf("claude CLI not found")
	}
	versionStr := claude.Version
	if versionStr == "" {
		versionStr = "installed"
	}
	prompt.Success.Printf("    claude CLI    ✓ %s\n", versionStr)

	if tmuxPath, tmuxErr := resolveTmux(); tmuxErr == nil {
		// Version matters, not just presence: leo passes agent env via
		// `new-session -e`, added in tmux 3.2. On an older tmux setup would
		// otherwise finish clean and every agent spawn would then fail
		// forever in the restart loop.
		if raw, ok := tmuxVersionFn(tmuxPath); ok {
			label := raw
			if label == "" {
				label = "installed"
			}
			prompt.Success.Printf("    tmux          ✓ %s\n", label)
		} else {
			prompt.Err.Printf("    tmux          ✗ %s is too old\n", raw)
			fmt.Println()
			fmt.Printf("  Leo needs tmux %d.%d or newer (it passes agent environment\n", prereq.MinTmuxMajor, prereq.MinTmuxMinor)
			fmt.Println("  via 'new-session -e', which older tmux does not support). Upgrade:")
			fmt.Println()
			fmt.Println("    brew upgrade tmux")
			fmt.Println()
			fmt.Println("  Then run 'leo setup' again.")
			return fmt.Errorf("tmux too old: %s", raw)
		}
	} else {
		prompt.Err.Println("    tmux          ✗ not found")
		fmt.Println()
		fmt.Println("  tmux is required for the chat daemon. Install it:")
		fmt.Println()
		fmt.Println("    brew install tmux")
		fmt.Println()
		fmt.Println("  Then run 'leo setup' again.")
		return fmt.Errorf("tmux not found")
	}

	fmt.Println()
	return nil
}

func checkWorkspaceWritable(workspace string) error {
	if err := os.MkdirAll(workspace, 0750); err != nil {
		return fmt.Errorf("cannot create workspace directory %s: %w", workspace, err)
	}
	testFile := filepath.Join(workspace, ".leo-write-test")
	if err := os.WriteFile(testFile, []byte(""), 0600); err != nil {
		return fmt.Errorf("workspace directory %s is not writable: %w", workspace, err)
	}
	os.Remove(testFile)
	return nil
}

func findExistingConfig(home string) (*config.Config, string) {
	defaultHome := filepath.Join(home, ".leo")

	cfgPath := filepath.Join(defaultHome, "leo.yaml")
	if cfg, err := config.Load(cfgPath); err == nil {
		return cfg, defaultHome
	}

	return nil, defaultHome
}

type scaffoldOptions struct {
	workspace, home, leoHome                     string
	cfg                                          *config.Config
	userPath, userName, role, about, preferences string
	timezone                                     string
}

func scaffoldWorkspace(opts scaffoldOptions) error {
	workspace := opts.workspace
	leoHome := opts.leoHome
	cfg := opts.cfg
	dirs := []string{
		leoHome,
		filepath.Join(leoHome, "state"),
		workspace,
		filepath.Join(workspace, "daily"),
		filepath.Join(workspace, "reports"),
		filepath.Join(workspace, "config"),
		filepath.Join(workspace, "scripts"),
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0750); err != nil {
			return fmt.Errorf("creating directory %s: %w", dir, err)
		}
	}

	// Write leo.yaml to leo home (always — merges existing + new settings)
	cfgPath := filepath.Join(leoHome, "leo.yaml")
	if err := config.Save(cfgPath, cfg); err != nil {
		return fmt.Errorf("writing config: %w", err)
	}
	prompt.Info.Printf("  Wrote %s\n", cfgPath)

	// Write USER.md (only if we collected new profile data)
	if opts.userName != "" {
		userContent, err := templates.RenderUserProfile(templates.UserProfileData{
			UserName:    opts.userName,
			Role:        opts.role,
			About:       opts.about,
			Preferences: opts.preferences,
			Timezone:    opts.timezone,
		})
		if err != nil {
			return fmt.Errorf("rendering user profile: %w", err)
		}
		if err := os.WriteFile(opts.userPath, []byte(userContent), 0644); err != nil {
			return fmt.Errorf("writing USER.md: %w", err)
		}
		prompt.Info.Printf("  Wrote %s\n", opts.userPath)
	}

	// Operational instructions and skills are served on demand via the
	// leo_skill MCP tool rather than written into the workspace, so no
	// CLAUDE.md or skills/*.md scaffolding happens here.

	// Write empty MCP config if not exists
	mcpPath := filepath.Join(workspace, "config", "mcp-servers.json")
	if _, err := os.Stat(mcpPath); os.IsNotExist(err) {
		if err := os.WriteFile(mcpPath, []byte("{}\n"), 0644); err != nil {
			return fmt.Errorf("writing mcp-servers.json: %w", err)
		}
	}

	return nil
}

// promptSetupMode asks whether Leo will run on this machine (server) or
// drive a remote Leo host over SSH (client). Returns true for client mode.
// Defaults to server for a fresh install and for hybrid configs (hosts
// plus any local primitives) so a re-run cannot silently clobber a
// server install. Only a strictly client-only config (IsClientOnly)
// defaults the prompt to client.
func promptSetupMode(reader *bufio.Reader, existing *config.Config) bool {
	defaultClient := existing != nil && existing.IsClientOnly()

	prompt.Bold.Println("Where will Leo run?")
	fmt.Println("  1) On this machine (server)   — supervise agents locally")
	fmt.Println("  2) On another machine (client) — drive a remote host over SSH")
	fmt.Println()

	defaultLabel := "1"
	if defaultClient {
		defaultLabel = "2"
	}
	answer := prompt.Prompt(reader, "Choice", defaultLabel)
	fmt.Println()
	return strings.TrimSpace(answer) == "2"
}

// runClientSetup writes a minimal client-only leo.yaml: a single entry in
// client.hosts plus default_host. When an existing config already names a
// different default host, the user is prompted before the new host takes
// over. The client path does not scaffold a workspace, check server
// prerequisites, or install the daemon.
func runClientSetup(reader *bufio.Reader, leoHome string, existing *config.Config) error {
	prompt.Bold.Println("Client setup")
	fmt.Println("  Leo will use SSH to run commands on the remote host.")
	fmt.Println("  The remote host must already have leo installed.")
	fmt.Println()

	nickname, host, err := promptClientHost(reader, existing)
	if err != nil {
		return err
	}

	if prompt.YesNo(reader, "Test SSH connectivity now?", true) {
		if err := testSSHConnectivity(host); err != nil {
			prompt.Warn.Printf("  ✗ SSH test failed: %v\n", err)
			if !prompt.YesNo(reader, "  Continue anyway?", true) {
				return fmt.Errorf("setup cancelled")
			}
		} else {
			prompt.Success.Printf("  ✓ Reached %s\n", nickname)
		}
	}

	defaultHost := resolveDefaultHost(reader, existing, nickname)
	cfg := buildClientConfig(existing, nickname, host, defaultHost)
	cfg.HomePath = leoHome

	prompt.Bold.Println("\nConfiguration Summary")
	fmt.Printf("  Leo home:     %s\n", leoHome)
	fmt.Printf("  Default host: %s  (%s)\n", cfg.Client.DefaultHost, host.SSH)
	fmt.Println()

	if !prompt.YesNo(reader, "Proceed with setup?", true) {
		return fmt.Errorf("setup cancelled")
	}

	for _, dir := range []string{leoHome, filepath.Join(leoHome, "state")} {
		if err := os.MkdirAll(dir, 0750); err != nil {
			return fmt.Errorf("creating directory %s: %w", dir, err)
		}
	}

	cfgPath := filepath.Join(leoHome, "leo.yaml")
	if err := config.Save(cfgPath, cfg); err != nil {
		return fmt.Errorf("writing config: %w", err)
	}
	prompt.Info.Printf("  Wrote %s\n", cfgPath)

	prompt.Bold.Printf("\nSetup complete! Leo home: %s\n", leoHome)
	fmt.Println()
	fmt.Println("Next steps:")
	fmt.Println("  leo agent list               # list agents on the remote host")
	fmt.Println("  leo agent spawn <template>   # spawn remotely")
	fmt.Println("  leo --host <name> ...        # target a different host for one command")
	return nil
}

// resolveDefaultHost decides which client.default_host should be written
// after adding nickname. It preserves the existing default when the user
// declines to replace it. With no existing default (or no existing
// config), the new nickname becomes the default.
func resolveDefaultHost(reader *bufio.Reader, existing *config.Config, nickname string) string {
	if existing == nil || existing.Client.DefaultHost == "" || existing.Client.DefaultHost == nickname {
		return nickname
	}
	label := fmt.Sprintf("  Replace default host %q with %q?", existing.Client.DefaultHost, nickname)
	if prompt.YesNo(reader, label, true) {
		return nickname
	}
	return existing.Client.DefaultHost
}

// promptClientHost gathers the fields needed for a single client.hosts
// entry, pre-populating defaults from existing.Client.DefaultHost when
// present. Returns the nickname (map key), the populated HostConfig, and
// any error encountered — notably io.EOF when stdin closes during a
// required field, so retry loops can exit cleanly.
func promptClientHost(reader *bufio.Reader, existing *config.Config) (string, config.HostConfig, error) {
	var (
		nicknameDefault string
		sshDefault      string
		portDefault     int
		leoPathDefault  string
	)
	if existing != nil && existing.Client.DefaultHost != "" {
		if h, ok := existing.Client.Hosts[existing.Client.DefaultHost]; ok {
			nicknameDefault = existing.Client.DefaultHost
			sshDefault = h.SSH
			leoPathDefault = h.LeoPath
			portDefault = extractPortFromSSHArgs(h.SSHArgs)
		}
	}

	nickname, err := prompt.PromptNonEmpty(reader, "Host nickname", nicknameDefault,
		"  A nickname is required (used as the map key in client.hosts).")
	if err != nil {
		return "", config.HostConfig{}, fmt.Errorf("reading host nickname: %w", err)
	}

	sshTarget, err := prompt.PromptNonEmpty(reader, "SSH target (user@host or ssh config alias)", sshDefault,
		"  An SSH target is required (e.g. alice@leo.example.com).")
	if err != nil {
		return "", config.HostConfig{}, fmt.Errorf("reading ssh target: %w", err)
	}

	port := prompt.PromptInt(reader, "SSH port (blank for default)", portDefault)
	leoPath := strings.TrimSpace(prompt.Prompt(reader, "Remote leo binary path", leoPathDefault))

	host := config.HostConfig{SSH: sshTarget, LeoPath: leoPath}
	if port > 0 {
		host.SSHArgs = []string{"-p", strconv.Itoa(port)}
	}
	return nickname, host, nil
}

// extractPortFromSSHArgs scans a flag/value slice for `-p <port>` and
// returns the parsed value, or 0 when missing/unparseable. A warning is
// printed for non-numeric values so a user doesn't silently lose a port
// they had set in a corrupted config.
func extractPortFromSSHArgs(args []string) int {
	for i := 0; i < len(args)-1; i++ {
		if args[i] != "-p" {
			continue
		}
		if p, err := strconv.Atoi(args[i+1]); err == nil {
			return p
		}
		prompt.Warn.Printf("  Ignoring non-numeric port %q from existing config\n", args[i+1])
		return 0
	}
	return 0
}

// testSSHConnectivity runs `ssh [ssh_args...] <target> <leo_path> version`
// with a 10-second context timeout and returns a non-nil error describing
// any failure. BatchMode=yes and ConnectTimeout=8 are prepended so the
// probe fails fast instead of blocking on host-key confirmation, password,
// or 2FA prompts during setup.
func testSSHConnectivity(host config.HostConfig) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	args := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=8"}
	args = append(args, host.SSHArgs...)
	args = append(args, host.SSH, host.RemoteLeoPath(), "version")
	cmd := sshExecFn(ctx, "ssh", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		trimmed := strings.TrimSpace(string(out))
		if trimmed == "" {
			return err
		}
		return fmt.Errorf("%w: %s", err, trimmed)
	}
	return nil
}

// buildClientConfig returns a fresh *config.Config with the given
// host/nickname added to client.hosts and default_host set to the
// pre-resolved defaultHost (see resolveDefaultHost). It is a pure
// function: existing map fields (Tasks/Templates/Client.Hosts) are
// deep-copied via maps.Clone so mutations cannot alias back into the
// caller's existing value. Fresh installs (existing == nil) produce a
// minimal config — nil Tasks/Templates maps stay nil so the emitted YAML
// does not carry empty `tasks: {}` / `templates: {}` keys.
func buildClientConfig(existing *config.Config, nickname string, host config.HostConfig, defaultHost string) *config.Config {
	cfg := &config.Config{}
	if existing != nil {
		*cfg = *existing
		cfg.Tasks = maps.Clone(existing.Tasks)
		cfg.Templates = maps.Clone(existing.Templates)
		cfg.Client.Hosts = maps.Clone(existing.Client.Hosts)
	}
	if cfg.Client.Hosts == nil {
		cfg.Client.Hosts = map[string]config.HostConfig{}
	}
	cfg.Client.Hosts[nickname] = host
	cfg.Client.DefaultHost = defaultHost
	return cfg
}

func promptUserProfile(reader *bufio.Reader, defaults templates.UserProfileData) (userName, role, about, preferences, timezone string) {
	prompt.Bold.Println("\nUser Profile")
	userName = prompt.Prompt(reader, "Your name", defaults.UserName)
	role = prompt.Prompt(reader, "Your role", defaults.Role)
	about = prompt.Prompt(reader, "About you (brief)", defaults.About)
	prefsDefault := defaults.Preferences
	if prefsDefault == "" {
		prefsDefault = "Direct and concise"
	}
	preferences = prompt.Prompt(reader, "Communication preferences", prefsDefault)
	tzDefault := defaults.Timezone
	if tzDefault == "" {
		tzDefault = "America/New_York"
	}
	timezone = prompt.Prompt(reader, "Timezone", tzDefault)
	return
}
