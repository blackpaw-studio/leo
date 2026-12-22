package schema

// FieldsFor returns the ordered field list for a section's form.
func FieldsFor(s Section) []Field {
	return registry[s]
}

// Excluded names yaml keys deliberately absent from the web UI, per section.
// Every entry is a reviewed decision — the drift test enforces that a config
// field is either registered here or excluded here.
var Excluded = map[Section][]string{
	// hosts is rendered as its own add/remove entries UI, not a flat field.
	SectionClient: {"hosts"},
	// api_token is a credential (literal or secret reference). It is edited
	// in leo.yaml only: the web UI never renders it, and a form save must
	// leave it untouched.
	SectionClientHost: {"api_token"},
	// harness_options is excluded from the flat registry on every scope
	// below: it's a map rendered by the dedicated harness-options sub-form
	// (internal/web/schema/harnessform.go + components/harness_options.html),
	// not a flat field — same excluded-with-own-UI pattern as client.hosts.
	// harness itself IS registered (KindSelect over harness.Names()).
	// provider is excluded on every scope below: the standalone providers
	// management page was removed (endpoints are becoming the harness's own
	// concern); the underlying config field is still parsed/validated for
	// backward compatibility but has no web-UI surface anymore.
	// permission_mode/bypass_permissions/remote_control/agent/allowed_tools/
	// disallowed_tools/append_system_prompt moved to harness_options
	// (Validate() rejects the flat fields outright now — see
	// docs/configuration/harnesses.md); the web UI must not write config
	// Validate rejects. The harness_options forms live at
	// internal/web/schema/harnessform.go +
	// components/harness_options.html — see docs/configuration/harnesses.md's
	// Web UI section.
	SectionDefaults: {"harness_options", "provider",
		"permission_mode", "bypass_permissions", "remote_control",
		"allowed_tools", "disallowed_tools", "append_system_prompt", "dispatch",
		// push is a nested struct rendered from SectionPushDefaults as an extra
		// field group (see handleDefaultsPage), like permissions on templates.
		"push"},
	// max_panes and main_pane_height are *int: the schema has no optional-int
	// kind, so they stay on the dispatch settings endpoint
	// (POST /dispatch/viewer/default).
	SectionDispatchViewer: {"max_panes", "main_pane_height"},
	SectionTask: {"harness_options", "provider",
		"permission_mode", "allowed_tools", "disallowed_tools", "append_system_prompt"},
	// permissions is a nested struct, not a flat field: it is rendered from
	// SectionPermissions as an extra field group inside the template form
	// (see handleTemplateEditPage), the same excluded-with-its-own-UI pattern
	// harness_options uses.
	SectionTemplate: {"harness_options", "provider",
		"permission_mode", "remote_control", "agent",
		"allowed_tools", "disallowed_tools", "append_system_prompt",
		"permissions", "push",
		// share (read grants) is a nested struct rendered from SectionShare
		// as an extra field group, like permissions.
		"share",
		// move (excludes and hooks for leo agent move/copy) is yaml-only:
		// nested lists the flat form can't render. A form save keeps it,
		// since the form edits a copy of the stored template.
		"move"},
}

// --- Shared field builders -------------------------------------------------
// These capture patterns repeated across process/task/template/session
// sections so the registry below stays declarative and DRY.

func fHarness() Field {
	return Field{Key: "harness", Label: "Harness", Kind: KindSelect, Options: "harnesses", Group: "Harness",
		Help: "Coding agent CLI driving this scope; options below are harness-specific"}
}

func fModel(group string) Field {
	return Field{Key: "model", Label: "Model", Kind: KindDatalist, Group: group}
}

func fChannels(group string) []Field {
	return []Field{
		{Key: "channels", Label: "Channels", Group: group},
		{Key: "dev_channels", Label: "Dev channels", Group: group, Help: "Overrides channels when LEO_ENV=dev"},
	}
}

func fAddDirs(group string, advanced bool) Field {
	return Field{Key: "add_dirs", Label: "Additional directories", Group: group, Advanced: advanced,
		Help: "Comma-separated paths added to the workspace"}
}

func fEnvironments(group string, advanced bool) Field {
	return Field{Key: "environments", Label: "Environments", Group: group, Advanced: advanced,
		Help: "Named environments (see the Environments page), comma-separated; merged left to right, later wins"}
}

func fEnv(group string, advanced bool) Field {
	return Field{Key: "env", Label: "Environment", Kind: KindEnvMap, Group: group, Advanced: advanced,
		Help: "KEY=VALUE, one per line"}
}

const pushGroup = "Push notifications"

// fPush builds the push-state fields in the given control kind.
func fPush(kind Kind) []Field {
	return []Field{
		{Key: "needs_input", Label: "Needs input", Kind: kind, Group: pushGroup,
			Help: "Push to paired phones when an agent needs permission, has a question, or awaits your input"},
		{Key: "finished", Label: "Finished", Kind: kind, Group: pushGroup,
			Help: "Push when an agent finishes its turn"},
		{Key: "errored", Label: "Errored", Kind: kind, Group: pushGroup,
			Help: "Push when an agent hits an error"},
		{Key: "chat", Label: "Chat messages", Kind: kind, Group: pushGroup,
			Help: "Push an agent's Leo Chat messages and questions"},
	}
}

var registry = map[Section][]Field{
	SectionDefaults: {
		fHarness(),
		{Key: "model", Label: "Model", Kind: KindDatalist, Group: "Model"},
		{Key: "max_turns", Label: "Max turns", Group: "Limits", Constraints: Constraints{Min: intp(0)}},
		{Key: "idle_suspend_after", Label: "Idle suspend after", Kind: KindDuration, Group: "Behavior", Advanced: true,
			Help: "Auto-suspend idle ephemeral agents, e.g. \"2h\"; empty disables"},
		// Unset is on, as for push defaults: a checked toggle clears the key.
		{Key: "turn_snapshots", Label: "Turn snapshots", Kind: KindBool, Group: "Behavior", Advanced: true,
			Help: "Record what each agent turn changes in its git workspace, so a turn can be reviewed, undone and redone"},
		{Key: "session", Label: "Session", Kind: KindSelect, Options: "default_sessions", Group: "Execution",
			Help: "default for oneshot tasks that set no session: resume continues the stored session, fresh starts a new one every run; empty = resume"},
		{Key: "session_rotate_after", Label: "Rotate session after", Group: "Execution", Constraints: Constraints{Min: intp(0)},
			Help: "default for oneshot tasks: start a fresh session after this many runs; 0 = never (ignored when the effective session is fresh)"},
		{Key: "dispatch_confinement", Label: "Dispatch cwd confinement", Kind: KindSelect, Options: "dispatch_confinements", Group: "Execution",
			Help: "whether a dispatch's cwd must stay in the calling agent's workspace: warn (default) allows it with a warning, enforce refuses it, off skips the check"},
		fEnvironments("Behavior", false),
	},

	SectionTask: append([]Field{
		{Key: "schedule", Label: "Schedule", Kind: KindCron, Group: "Schedule", Constraints: Constraints{Required: true}},
		{Key: "timezone", Label: "Timezone", Group: "Schedule"},
		{Key: "enabled", Label: "Enabled", Group: "Schedule"},
		{Key: "prompt_file", Label: "Prompt file", Group: "Prompt", Constraints: Constraints{Required: true}},
		fHarness(),
		fModel("Model"),
		{Key: "max_turns", Label: "Max turns", Group: "Model", Constraints: Constraints{Min: intp(0)}},
		{Key: "timeout", Label: "Timeout", Kind: KindDuration, Group: "Execution"},
		{Key: "retries", Label: "Retries", Group: "Execution", Constraints: Constraints{Min: intp(0)}},
		{Key: "silent", Label: "Silent", Group: "Execution"},
		{Key: "session", Label: "Session", Kind: KindSelect, Options: "task_sessions", Group: "Execution",
			Help: "inherit uses defaults.session (built-in resume); resume continues the task's stored session; fresh starts a new one every run (oneshot only)"},
		{Key: "session_rotate_after", Label: "Rotate session after", Group: "Execution", Constraints: Constraints{Min: intp(0)},
			Help: "start a fresh session after this many runs; 0 = inherit default (never if no default) (oneshot, session: resume)"},
		{Key: "runtime", Label: "Runtime", Kind: KindSelect, Options: "runtimes", Group: "Execution", Default: "oneshot",
			Help: "persistent delivers into a supervised agent instead of spawning claude -p"},
		{Key: "template", Label: "Template", Kind: KindSelect, Options: "templates", Group: "Execution",
			Help: "named template from the templates: block; empty runs in the owner agent if set, else derives an implicit agent from this task"},
		{Key: "queue_max", Label: "Queue max", Group: "Execution", Help: "max queued firings; 0 = default (5)", Default: 5},
		{Key: "channels", Label: "Channels", Group: "Notifications"},
		{Key: "dev_channels", Label: "Dev channels", Group: "Notifications", Help: "Overrides channels when LEO_ENV=dev"},
		{Key: "notify_on_fail", Label: "Notify on fail", Group: "Notifications"},
		{Key: "owner", Label: "Chat owner", Group: "Notifications",
			Help: "Agent whose Leo Chat thread gets this task's cards. On a persistent task with no template, also the existing agent the task runs in (resumed if stopped, never spawned); empty picks the persistent target, the workspace's agent, or assistant"},
	}, Field{Key: "workspace", Label: "Workspace", Group: "Advanced", Advanced: true}, fEnvironments("Advanced", true), fEnv("Advanced", true)),

	SectionTemplate: append([]Field{
		{Key: "workspace", Label: "Workspace", Group: "General"},
		fHarness(),
		fModel("Model"),
		{Key: "max_turns", Label: "Max turns", Group: "Model", Constraints: Constraints{Min: intp(0)}},
	}, append(fChannels("Channels"), []Field{
		{Key: "mcp_config", Label: "MCP config", Group: "Advanced", Advanced: true, Help: "Path to an MCP server config file"},
		fAddDirs("Advanced", true),
		fEnvironments("Advanced", true),
		fEnv("Advanced", true),
		{Key: "idle_suspend_after", Label: "Idle suspend after", Kind: KindDuration, Group: "Advanced", Advanced: true,
			Help: "Auto-suspend idle ephemeral agents, e.g. \"2h\"; empty disables"},
		{Key: "turn_snapshots", Label: "Turn snapshots", Kind: KindTriBool, Group: "Advanced", Advanced: true,
			Help: "Record what each turn of this template's agents changes in their git workspace, for review, undo and redo"},
		{Key: "delegation_profile", Label: "Delegation profile", Kind: KindSelect, Options: "delegation_profiles", Group: "Advanced", Advanced: true,
			Help: "Delegation profile this template's agents (and their dispatches) route roles through; empty = use the active profile"},
		{Key: "isolation", Label: "Isolation", Kind: KindSelect, Options: "isolations", Group: "Advanced", Advanced: true,
			Help: "worktree runs dispatches of this template from a throwaway Git worktree at committed HEAD"},
	}...)...),

	// Rendered inside the template form's Advanced section, alongside the
	// other advanced template fields — the advanced <details> emits no group
	// labels, so Group matches theirs rather than naming a heading that never
	// renders. Every list is comma-separated; an empty list means
	// unrestricted, so denying a tool outright is how you take a capability
	// away completely.
	SectionPermissions: {
		{Key: "deny_tools", Label: "Deny tools", Group: "Advanced", Advanced: true,
			Help: "Leo MCP tools this template's agents cannot use, e.g. leo_spawn_agent"},
		{Key: "can_message", Label: "Can message", Group: "Advanced", Advanced: true,
			Help: "Agents this template may message; supports globs (scout-*). Empty means any"},
		{Key: "can_spawn", Label: "Can spawn", Group: "Advanced", Advanced: true,
			Help: "Templates this template may spawn. Empty means any"},
		{Key: "can_consult", Label: "Can consult", Group: "Advanced", Advanced: true,
			Help: "Templates this template may consult. Empty means any"},
	},

	// templates.*.share: who may run read-only dispatches (target_agent) in
	// this template's agents' workspaces. Same Advanced grouping as
	// SectionPermissions.
	SectionShare: {
		{Key: "readable_by", Label: "Readable by", Group: "Advanced", Advanced: true,
			Help: "Root callers allowed read-only dispatches into this template's agents' workspaces: agent:<name>, template:<name> or task:<name>. No wildcards; empty grants no one"},
	},

	// Defaults show toggles: an unset state is on, so a checked toggle clears
	// its key rather than writing an explicit true.
	SectionPushDefaults: fPush(KindBool),
	// Templates show inherit/on/off; inherit removes the key.
	SectionPushTemplate: fPush(KindTriBool),

	SectionDispatchViewer: {
		{Key: "placement", Label: "Placement", Kind: KindSelect, Options: "dispatch_placements", Group: "Dispatch viewer",
			Help: "Where interactive dispatch viewers open; unset is pane, or window on a Leo.app-managed install"},
	},

	SectionEnvironment: {
		{Key: "env", Label: "Variables", Kind: KindEnvMap, Group: "General",
			Help: "KEY=VALUE, one per line. Absolute paths only — a literal ~ is not expanded"},
	},

	SectionClientHost: {
		{Key: "ssh", Label: "SSH", Group: "General", Help: "user@host"},
		{Key: "ssh_args", Label: "SSH args", Group: "General"},
		{Key: "leo_path", Label: "Leo path", Group: "General"},
		{Key: "tmux_path", Label: "Tmux path", Group: "General"},
		{Key: "api_url", Label: "API URL", Group: "Messaging",
			Help: "base URL of that host's leo web listener, for agent@host messaging; needs api_token in leo.yaml"},
		{Key: "api_client", Label: "API client name", Group: "Messaging",
			Help: "this host's name in the remote's api_clients; empty = lowercased short hostname"},
	},

	SectionWeb: {
		{Key: "enabled", Label: "Enabled", Group: "General"},
		{Key: "port", Label: "Port", Group: "General", Default: 8370, Constraints: Constraints{Min: intp(1), Max: intp(65535)},
			Warning: "Changing port or bind can lock you out of this UI; requires service restart"},
		{Key: "bind", Label: "Bind", Group: "General", Default: "127.0.0.1",
			Warning: "Changing port or bind can lock you out of this UI; requires service restart",
			Help:    "empty = 127.0.0.1 (loopback only)"},
		{Key: "allowed_hosts", Label: "Allowed hosts", Group: "General",
			Warning: "Removing your own address here will block your browser"},
		{Key: "trusted_proxies", Label: "Trusted proxies", Group: "General",
			Help: "IPs or CIDRs permitted to authenticate with the Remote-User header"},
		{Key: "public_urls", Label: "Public URLs", Group: "General",
			Help: "origins `leo pair` advertises to phones, e.g. https://leo.example.com; empty = LAN addresses"},
	},

	SectionBrief: {
		{Key: "enabled", Label: "Agent briefs", Group: "General", Default: false,
			Help: "Agents keep a short summary of their work. Uses a few tokens when it changes."},
	},

	SectionClient: {
		{Key: "default_host", Label: "Default host", Group: "General", Help: "default remote host for leo agent commands"},
	},
}
