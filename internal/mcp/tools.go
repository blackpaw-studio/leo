package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/blackpaw-studio/leo/internal/consult"
	"github.com/blackpaw-studio/leo/internal/harness/claude/bridgemod"
	"github.com/blackpaw-studio/leo/internal/leotools"
	"github.com/blackpaw-studio/leo/internal/templates"
	"github.com/blackpaw-studio/leo/internal/tmux"
)

// msgPrefixFormat is the wire format prepended to a delivered message so the
// recipient can identify the sender. Keep in sync with any consumer that parses it.
const msgPrefixFormat = leotools.MessagePrefixFormat

const maxWaitTimeout = consult.RunTimeout - time.Second

func optionalTimeout(args map[string]any, key string) (time.Duration, error) {
	seconds, ok := args[key].(float64)
	if !ok {
		return 0, nil
	}
	if seconds < 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds > float64(time.Duration(1<<63-1))/float64(time.Second) {
		return 0, fmt.Errorf("%s must be non-negative", key)
	}
	return time.Duration(seconds * float64(time.Second)), nil
}

func clampWaitTimeout(timeout time.Duration) time.Duration {
	if timeout > maxWaitTimeout {
		return maxWaitTimeout
	}
	return timeout
}

// toolDef is the MCP wire shape for a tool.
type toolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// toolHandler runs a tool against the given args and returns a text result.
type toolHandler func(args map[string]any) (string, error)

// registry holds the tool definitions and their handlers.
type registry struct {
	defs               []toolDef
	handlers           map[string]toolHandler
	contextualHandlers map[string]func(context.Context, map[string]any) (string, error)
	// denied records tools this agent's template took away, so a call to one
	// reports why rather than claiming the tool does not exist. A model that
	// remembers a tool from an earlier session will call it even though
	// tools/list hides it.
	denied map[string]bool
	// perms is the template's permission set, consulted both when
	// registering tools and inside the handlers whose arguments it narrows.
	perms leotools.Permissions
	// dispatchID is the caller's LEO_DISPATCH_ID, set only inside a
	// leo_dispatch subagent. Such a subagent inherits its orchestrator's
	// LEO_PROCESS_NAME, so this is the only thing that tells them apart.
	dispatchID string
	// task and runID are LEO_TASK and LEO_RUN_ID, set only in a headless
	// task run.
	task, runID string
	// attentionToken is the caller's LEO_ATTENTION_TOKEN: the identity
	// leo_progress reports under. Empty outside a hook-launched agent.
	attentionToken string
	// remote reaches peer hosts' api_clients routes for agent@host messaging.
	remote *remoteClient
	// clientTools is this agent's view of the daemon's client tools; nil in
	// local-only mode, where there is no daemon to ask.
	clientTools *clientToolsView
	// clientMu guards the per-session client state below: initialize sets it
	// on one request goroutine and later requests read it on others.
	clientMu sync.Mutex
	// clientName is the MCP client's initialize clientInfo.name, and
	// nativeClientTools whether that client honors list_changed.
	clientName        string
	nativeClientTools bool
	// fallbackSampled and fallbackOn record whether the fallback tools are
	// listed. The daemon's ever_registered flag is read once, at the first
	// tools/list, so a non-honoring client's list never changes mid-session.
	fallbackSampled, fallbackOn bool
	// watch is the list_changed machinery runWith attaches to a session.
	watch clientToolsWatch
	// briefOn is whether briefs are on for this machine: leo_brief is
	// listed only while it holds (see visibleDefs).
	briefOn atomic.Bool
	// briefClient reports to the daemon what this server offers. briefReported
	// is what the daemon was last told and briefSent whether this process has
	// reported at all (its first report is always sent), serialized by
	// briefReportMu.
	briefClient   *daemonClient
	briefReportMu sync.Mutex
	briefReported bool
	briefSent     bool
	// noTools marks a server started outside any leo session; it registers
	// nothing.
	noTools bool
}

// registryOption adjusts a registry before its tools are registered.
type registryOption func(*registry)

// callerName is the agent name to report as the caller. Inside a dispatch the
// process name is the child's own and names no agent, so it is left out and the
// dispatch id identifies the caller instead.
func (r *registry) callerName(processName string) string {
	if r.dispatchID != "" {
		return ""
	}
	return processName
}

// withNoTools leaves the registry empty: a server outside any leo session.
func withNoTools() registryOption {
	return func(r *registry) { r.noTools = true }
}

// withDispatchID marks the registry as serving a leo_dispatch subagent.
func withDispatchID(id string) registryOption {
	return func(r *registry) { r.dispatchID = id }
}

// newRegistry builds the Leo tool surface bound to the given daemon client
// and process name (the "self" the slash commands operate on). Local tools
// (currently just leo_skill) are always registered. When client is nil (no
// daemon listener reachable), the daemon-backed tools are omitted entirely
// rather than registered with a handler that would nil-deref or fail on
// every call.
//
// perms is the spawning template's permission set (zero value =
// unrestricted). Denied tools are never registered at all, which removes them
// from tools/list and the handler map in one move; the Can* allowlists are
// enforced inside the handlers they narrow, before the daemon is called.
func newRegistry(client *daemonClient, processName string, perms leotools.Permissions, opts ...registryOption) *registry {
	r := &registry{
		handlers:           make(map[string]toolHandler),
		contextualHandlers: make(map[string]func(context.Context, map[string]any) (string, error)),
		denied:             make(map[string]bool),
		perms:              perms,
		remote:             newRemoteClient(),
	}
	for _, opt := range opts {
		opt(r)
	}
	if r.noTools {
		return r
	}

	objectSchema := func(props map[string]any, required ...string) map[string]any {
		s := map[string]any{
			"type":       "object",
			"properties": props,
			// Mirrors the check in rejectUnknownArgs: an unknown key is an
			// error, not a silently ignored typo.
			"additionalProperties": false,
		}
		if len(required) > 0 {
			s["required"] = required
		}
		return s
	}
	emptyArgs := objectSchema(map[string]any{})

	r.add(toolDef{
		Name:        "leo_skill",
		Description: "Load Leo's operational instructions on demand. Call with no arguments to list available skills (managing scheduled tasks, reading/debugging logs, daemon control, config reference, workspace maintenance, agent management including dispatch). Call with `name` set to a skill name to get that skill's full step-by-step instructions. Use this whenever you need to operate Leo.",
		InputSchema: objectSchema(map[string]any{
			"name": map[string]any{"type": "string", "description": "Skill name (with or without .md), e.g. \"managing-tasks\". Omit to list all available skills."},
		}),
	}, func(args map[string]any) (string, error) {
		return handleLeoSkill(args, perms)
	})

	if client == nil {
		return r
	}
	if processName != "" {
		r.clientTools = newClientToolsView(client, processName, perms)
	}

	r.add(toolDef{
		Name:        "leo_clear",
		Description: "Clear the supervised Claude's conversation context. With the leo bridge it runs once the current turn ends; without it, '/clear' + Enter is typed via tmux, which interrupts the current turn. Either way, reply via the channel BEFORE calling this tool, never after.",
		InputSchema: emptyArgs,
	}, func(args map[string]any) (string, error) {
		if err := client.agentCommand(processName, "clear"); err != nil {
			return "", err
		}
		return "Clearing context for process " + processName, nil
	})

	r.add(toolDef{
		Name:        "leo_compact",
		Description: "Compact the supervised Claude's conversation context. With the leo bridge it runs once the current turn ends; without it, '/compact' + Enter is typed via tmux, which interrupts the current turn. Either way, reply via the channel BEFORE calling this tool, never after.",
		InputSchema: emptyArgs,
	}, func(args map[string]any) (string, error) {
		if err := client.agentCommand(processName, "compact"); err != nil {
			return "", err
		}
		return "Compacting context for process " + processName, nil
	})

	r.add(toolDef{
		Name:        "leo_interrupt",
		Description: "Interrupt the current operation in the supervised Claude (through the leo bridge when it has one, else Escape sent repeatedly via tmux). Use for the /stop slash command.",
		InputSchema: emptyArgs,
	}, func(args map[string]any) (string, error) {
		if err := client.interrupt(processName); err != nil {
			return "", err
		}
		return "Interrupted process " + processName, nil
	})

	r.add(toolDef{
		Name:        "leo_list_tasks",
		Description: "List all configured Leo scheduled tasks with their schedule, enabled state, and next run time.",
		InputSchema: emptyArgs,
	}, func(args map[string]any) (string, error) {
		data, err := client.listTasks()
		if err != nil {
			return "", err
		}
		return string(data), nil
	})

	r.add(toolDef{
		Name:        "leo_run_task",
		Description: "Trigger a configured Leo task to run immediately (out of schedule).",
		InputSchema: objectSchema(map[string]any{
			"name": map[string]any{"type": "string", "description": "Task name as defined in leo.yaml."},
		}, "name"),
	}, func(args map[string]any) (string, error) {
		name, err := stringArg(args, "name")
		if err != nil {
			return "", err
		}
		if _, err := client.runTask(name); err != nil {
			return "", err
		}
		return "Started task " + name, nil
	})

	r.add(toolDef{
		Name:        "leo_toggle_task",
		Description: "Toggle a Leo task's enabled state (enabled → disabled, disabled → enabled). Persists to leo.yaml.",
		InputSchema: objectSchema(map[string]any{
			"name": map[string]any{"type": "string", "description": "Task name as defined in leo.yaml."},
		}, "name"),
	}, func(args map[string]any) (string, error) {
		name, err := stringArg(args, "name")
		if err != nil {
			return "", err
		}
		data, err := client.toggleTask(name)
		if err != nil {
			return "", err
		}
		return string(data), nil
	})

	r.add(toolDef{
		Name:        "leo_list_templates",
		Description: "List all Leo agent templates available for spawning ephemeral agents.",
		InputSchema: emptyArgs,
	}, func(args map[string]any) (string, error) {
		data, err := client.listTemplates()
		if err != nil {
			return "", err
		}
		return string(data), nil
	})

	r.add(toolDef{
		Name:        "leo_spawn_agent",
		Description: allowNote("Spawn an ephemeral Leo agent from a template, optionally against a repo. Returns the agent's name and workspace path.", "spawn these templates", perms.CanSpawn),
		InputSchema: objectSchema(map[string]any{
			"template":     map[string]any{"type": "string", "description": "Template name as defined in leo.yaml templates section."},
			"repo":         map[string]any{"type": "string", "description": "Optional target repo as 'owner/repo' (cloned to a worktree) or a workspace name. Omit to run the template as-is in its own workspace; the agent is named after the template."},
			"name":         map[string]any{"type": "string", "description": "Optional explicit agent name; if omitted, generated from template+repo (or just the template name when repo is omitted)."},
			"environments": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": environmentsParamDescription},
		}, "template"),
	}, func(args map[string]any) (string, error) {
		template, err := stringArg(args, "template")
		if err != nil {
			return "", err
		}
		if !perms.AllowsSpawn(template) {
			return "", denialError("spawn template", template, "templates", perms.CanSpawn)
		}
		repo, _ := args["repo"].(string)
		name, _ := args["name"].(string)
		environments, err := stringListArg(args, "environments")
		if err != nil {
			return "", err
		}
		data, err := client.spawnAgent(template, repo, name, environments)
		if err != nil {
			return "", err
		}
		return string(data), nil
	})

	r.add(toolDef{
		Name:        "leo_set_agent_environments",
		Description: allowNote("Re-point a running or stopped ephemeral agent at a different ordered list of named environments (for example another account) and restart it with its conversation resumed where possible. An empty list clears the override so the template's environments apply. You may only change agents whose template you may spawn.", "change agents of these templates", perms.CanSpawn),
		InputSchema: objectSchema(map[string]any{
			"name":         map[string]any{"type": "string", "description": "Agent name returned by leo_list_agents."},
			"environments": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": environmentsParamDescription},
		}, "name"),
	}, func(args map[string]any) (string, error) {
		name, err := stringArg(args, "name")
		if err != nil {
			return "", err
		}
		environments, err := stringListArg(args, "environments")
		if err != nil {
			return "", err
		}
		template, err := client.agentTemplate(name)
		if err != nil {
			return "", err
		}
		if !perms.AllowsSpawn(template) {
			return "", denialError("change the environments of an agent from template", template, "templates", perms.CanSpawn)
		}
		data, err := client.setAgentEnvironments(name, environments)
		if err != nil {
			return "", err
		}
		return string(data), nil
	})

	r.add(toolDef{
		Name:        "leo_list_agents",
		Description: "List all running ephemeral Leo agents with their name, status, and workspace. With `host` (a key in client.hosts), list that peer Leo host's agents instead: only the ones you may message with agent@host, name and status only.",
		InputSchema: objectSchema(map[string]any{
			"host": map[string]any{"type": "string", "description": "Optional peer host name from client.hosts. Omit to list this host's agents."},
		}),
	}, func(args map[string]any) (string, error) {
		if host, _ := args["host"].(string); host != "" {
			return r.listRemoteAgents(client, host)
		}
		data, err := client.listAgents()
		if err != nil {
			return "", err
		}
		return string(data), nil
	})

	r.add(toolDef{
		Name:        "leo_stop_agent",
		Description: "Stop a running ephemeral Leo agent by name.",
		InputSchema: objectSchema(map[string]any{
			"name": map[string]any{"type": "string", "description": "Agent name (or shorthand) returned by leo_list_agents."},
		}, "name"),
	}, func(args map[string]any) (string, error) {
		name, err := stringArg(args, "name")
		if err != nil {
			return "", err
		}
		if _, err := client.stopAgent(name); err != nil {
			return "", err
		}
		return "Stopped agent " + name, nil
	})

	r.add(toolDef{
		Name:        "leo_agent_move",
		Description: "Hand an ephemeral agent off to another leo host (a client.hosts entry): its workspace, conversation and git state follow it and it resumes there. A busy agent is refused unless force, which cuts its turn off. Returns the move job at once; moving yourself ends this session, and the move finishes in the daemon.",
		InputSchema: objectSchema(map[string]any{
			"name":          map[string]any{"type": "string", "description": "Agent name (or shorthand) returned by leo_list_agents."},
			"to":            map[string]any{"type": "string", "description": "Destination host, a client.hosts entry."},
			"force":         map[string]any{"type": "boolean", "description": "Move a busy agent anyway, cutting its turn off."},
			"fresh_session": freshSessionSchema,
		}, "name", "to"),
	}, func(args map[string]any) (string, error) {
		name, err := stringArg(args, "name")
		if err != nil {
			return "", err
		}
		to, err := stringArg(args, "to")
		if err != nil {
			return "", err
		}
		force, _ := args["force"].(bool)
		body := map[string]any{"mode": "move", "to": to, "force": force}
		if fresh, _ := args["fresh_session"].(bool); fresh {
			body["fresh_session"] = true
		}
		data, err := client.moveAgent(name, body)
		if err != nil {
			return "", err
		}
		return string(data), nil
	})

	r.add(toolDef{
		Name:        "leo_agent_copy",
		Description: allowNote("Fork an ephemeral agent into an independent copy, on this host or another (to, a client.hosts entry): it starts from the same conversation and workspace state, in its own workspace and git branch, and the source keeps running. Returns the copy job at once. You may only copy agents whose template you may spawn.", "copy agents of these templates", perms.CanSpawn),
		InputSchema: objectSchema(map[string]any{
			"name":          map[string]any{"type": "string", "description": "Agent name (or shorthand) returned by leo_list_agents."},
			"to":            map[string]any{"type": "string", "description": "Destination host, a client.hosts entry; omit to copy on this host."},
			"new_name":      map[string]any{"type": "string", "description": "The copy's name; default <name>-copy."},
			"branch":        map[string]any{"type": "string", "description": "The copy's git branch; default <branch>-<copy name>. Required when HEAD is detached."},
			"fresh_session": freshSessionSchema,
		}, "name"),
	}, func(args map[string]any) (string, error) {
		name, err := stringArg(args, "name")
		if err != nil {
			return "", err
		}
		body := map[string]any{"mode": "copy"}
		if fresh, _ := args["fresh_session"].(bool); fresh {
			body["fresh_session"] = true
		}
		for arg, field := range map[string]string{"to": "to", "new_name": "name", "branch": "branch"} {
			v, err := optionalStringArg(args, arg)
			if err != nil {
				return "", err
			}
			if v != "" {
				body[field] = v
			}
		}
		template, err := client.agentTemplate(name)
		if err != nil {
			return "", err
		}
		// A copy is a spawn: a template denied leo_spawn_agent cannot copy.
		if perms.DeniesTool("leo_spawn_agent") {
			return "", errors.New("copying an agent is not permitted: this agent's template denies leo_spawn_agent")
		}
		if !perms.AllowsSpawn(template) {
			return "", denialError("copy an agent from template", template, "templates", perms.CanSpawn)
		}
		data, err := client.moveAgent(name, body)
		if err != nil {
			return "", err
		}
		return string(data), nil
	})

	r.add(toolDef{
		Name:        "leo_send_message",
		Description: allowNote("Send a text message to another *running* Leo agent or process (see leo_list_agents). It arrives in the recipient's prompt as a new turn, prefixed with your name, and returns immediately without their reply. 'to' is the target's name, or agent@host for an agent on another Leo host (a key in client.hosts; delivered as a single line, no reply is returned, and it fails if the host is offline); 'message' is the text. NOT for asking a different model a question — to consult a model by name (\"consult fable\", \"ask codex\"), use leo_consult instead; those names are templates, not agents.", "message", perms.CanMessage),
		InputSchema: objectSchema(map[string]any{
			"to":      map[string]any{"type": "string", "description": "Target agent/process name (as shown by leo_list_agents or leo status), or agent@host for a peer host (see leo_list_agents with host)."},
			"message": map[string]any{"type": "string", "description": "The message body to deliver."},
		}, "to", "message"),
	}, func(args map[string]any) (string, error) {
		to, err := stringArg(args, "to")
		if err != nil {
			return "", err
		}
		message, err := stringArg(args, "message")
		if err != nil {
			return "", err
		}
		if to == processName {
			return "", fmt.Errorf("cannot send a message to yourself (%q)", processName)
		}
		agent, host, isRemote, err := parseTarget(to)
		if err != nil {
			return "", err
		}
		if !perms.AllowsMessage(to) {
			return "", denialError("message", to, "targets", perms.CanMessage)
		}
		if isRemote {
			return r.sendRemote(client, processName, agent, host, message)
		}
		body := fmt.Sprintf(msgPrefixFormat, processName, message)
		if err := client.sendMessage(to, processName, body); err != nil {
			return "", err
		}
		return "Sent message to " + to, nil
	})

	r.addContext(toolDef{
		Name:        "leo_consult",
		Description: allowNote(consultDescription, "consult these templates", perms.CanConsult),
		InputSchema: objectSchema(map[string]any{
			"template": map[string]any{"type": "string", "description": "Template name from leo.yaml supplying harness/model/env."},
			"prompt":   map[string]any{"type": "string", "description": "Self-contained question for the consultant."},
			"model":    map[string]any{"type": "string", "description": "Optional model override, validated against the template's harness."},
			"fork":     map[string]any{"type": "boolean", "description": forkConsultDescription},
		}, "prompt"),
	}, func(ctx context.Context, args map[string]any) (string, error) {
		// A bridged claude session's leo-bridge mod answers a fork consult
		// itself; one that reaches the server had no mod to answer it.
		if fork, _ := args["fork"].(bool); fork {
			return "", errors.New("fork consult needs a bridged claude session")
		}
		template, err := stringArg(args, "template")
		if err != nil {
			return "", err
		}
		if !perms.AllowsConsult(template) {
			return "", denialError("consult template", template, "templates", perms.CanConsult)
		}
		prompt, err := stringArg(args, "prompt")
		if err != nil {
			return "", err
		}
		model, _ := args["model"].(string)
		// Inside a dispatch the process name is the child's own and names no
		// agent; the dispatch id parents the consult under it.
		from := processName
		if r.dispatchID != "" {
			from = ""
		}
		data, err := client.consult(ctx, from, r.dispatchID, template, model, prompt)
		if err != nil {
			return "", err
		}
		var result struct {
			Harness string `json:"harness"`
			Model   string `json:"model"`
			Text    string `json:"text"`
		}
		if err := json.Unmarshal(data, &result); err != nil || result.Text == "" {
			return string(data), nil
		}
		return fmt.Sprintf("[consult · %s/%s]\n%s", result.Harness, result.Model, result.Text), nil
	})

	r.addContext(toolDef{
		Name: "leo_dispatch", Description: allowNote("Run a subagent on the template's harness/model in your project directory. By default (mode interactive) it runs a real TUI, usually split as a pane in your current tmux window (falling back to a separate window, or a background session if your caller can't be resolved), that the user may watch; the result comes from the harness's own turn hooks. Pass mode headless for a plain background run with no TUI (the daemon also falls back to headless, and says so, when interactive is impossible). Send every follow-up through leo_send_dispatch; never ask the user to type into the pane. Returns immediately. With notify on (default), end your turn: the completion message carries the result. leo_wait only to block within this turn; if the notification says truncated, read the full text with leo_dispatch_output; codex/opencode callers collect with leo_wait. An interactive pane closes as soon as a turn's complete result reaches you (release_on_finish, on by default for every role), but the run is kept for 7 days with its session, cwd and worktree: a leo_send_dispatch follow-up reopens it. leo_release it once you are done with it; pass release_on_finish false to keep the pane open instead. A subagent running as a read-only role may dispatch role explore only (the daemon refuses implement, template dispatches and the rest).", "dispatch to these templates", perms.CanConsult),
		InputSchema: objectSchema(map[string]any{"template": map[string]any{"type": "string"}, "role": map[string]any{"type": "string"}, "prompt": map[string]any{"type": "string"}, "model": map[string]any{"type": "string"}, "effort": map[string]any{"type": "string"}, "cwd": map[string]any{"type": "string", "description": "defaults to your current directory; must be inside your own workspace, a Git worktree of the same repo, or your harness scratch dir, else it is warned or refused per defaults.dispatch_confinement; to read another agent's workspace use target_agent"}, "name": map[string]any{"type": "string"}, "mode": map[string]any{"type": "string", "enum": []string{"headless", "interactive"}, "description": "defaults to interactive; headless runs without a TUI"}, "notify": map[string]any{"type": "boolean", "description": "notify the caller when complete; defaults to true"}, "release_on_finish": map[string]any{"type": "boolean", "description": releaseOnFinishSchemaDescription}, "isolation": map[string]any{"type": "string", "enum": []string{"worktree"}, "description": "run from a managed Git worktree created at the current committed HEAD"}, "timeout_seconds": map[string]any{"type": "number", "description": "optional run cap in seconds; unlimited when omitted"}, "environments": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": dispatchEnvironmentsParamDescription}, "additional_mcp_servers": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": dispatchAdditionalMCPServersParamDescription}, "target_agent": map[string]any{"type": "string", "description": dispatchTargetAgentParamDescription}}, "prompt"),
	}, func(ctx context.Context, args map[string]any) (string, error) {
		template, _ := args["template"].(string)
		role, _ := args["role"].(string)
		if (template == "" && role == "") || (template != "" && role != "") {
			return "", fmt.Errorf("exactly one of template or role is required")
		}
		resolvedTemplate := template
		if role != "" {
			resolved, err := client.resolveRole(ctx, role, r.callerName(processName), r.dispatchID)
			if err != nil {
				return "", err
			}
			resolvedTemplate = resolved.Template
		}
		if !perms.AllowsConsult(resolvedTemplate) {
			return "", denialError("dispatch template", resolvedTemplate, "templates", perms.CanConsult)
		}
		prompt, err := stringArg(args, "prompt")
		if err != nil {
			return "", err
		}
		model, _ := args["model"].(string)
		effort, _ := args["effort"].(string)
		cwd, _ := args["cwd"].(string)
		targetAgent, _ := args["target_agent"].(string)
		// A target_agent run's cwd is the target's workspace, chosen by the
		// daemon; only a plain dispatch defaults to this server's cwd.
		if cwd == "" && targetAgent == "" {
			cwd, _ = os.Getwd()
		}
		name, _ := args["name"].(string)
		// An omitted mode is resolved by the daemon (interactive by default).
		var mode consult.Mode
		if raw, ok := args["mode"].(string); ok && raw != "" {
			mode = consult.Mode(raw)
		}
		if mode != "" && mode != consult.ModeHeadless && mode != consult.ModeInteractive {
			return "", fmt.Errorf("mode must be headless or interactive")
		}
		timeout, err := optionalTimeout(args, "timeout_seconds")
		if err != nil {
			return "", err
		}
		var notify *bool
		if raw, ok := args["notify"].(bool); ok {
			notify = &raw
		}
		var releaseOnFinish *bool
		if raw, ok := args["release_on_finish"].(bool); ok {
			releaseOnFinish = &raw
		}
		isolation, _ := args["isolation"].(string)
		environments, err := stringListArg(args, "environments")
		if err != nil {
			return "", err
		}
		additionalMCPServers, err := stringListArg(args, "additional_mcp_servers")
		if err != nil {
			return "", err
		}
		callerPane, _ := tmux.CallerPaneFromEnv(os.Environ())
		// Inside a dispatch the process name is the child's own (dispatch:<id>)
		// and names no agent; the parent dispatch carries the attribution.
		caller := processName
		if r.dispatchID != "" {
			caller = ""
		}
		request := consult.Request{Caller: caller, ParentDispatchID: r.dispatchID, CallerPaneID: callerPane, CallerBridgeKey: os.Getenv(bridgemod.EnvAgent), Template: template, Role: role, Model: model, Effort: effort, Prompt: prompt, Cwd: cwd, Name: name, Timeout: timeout, Mode: mode, Notify: notify, ReleaseOnFinish: releaseOnFinish, Isolation: isolation, Environments: environments, AdditionalMCPServers: additionalMCPServers, TargetAgent: targetAgent}
		if role != "" {
			request.Template = resolvedTemplate
		}
		started, err := client.dispatch(ctx, request)
		if err != nil {
			return "", err
		}
		placement := formatDispatchPlacement(started)
		if started.Note != "" {
			placement += "\n" + started.Note
		}
		prefix := ""
		if role != "" {
			prefix = role + "→" + resolvedTemplate + " · "
		}
		text := fmt.Sprintf("%s%s (%s/%s) · %s%s\nwatch: leo dispatch watch %s", prefix, started.ID, started.Harness, started.Model, started.Cwd, placement, started.ID)
		for _, w := range started.Warnings {
			text += "\nwarning: " + w
		}
		return text, nil
	})

	r.registerChat(client, processName, objectSchema)
	r.registerProgress(client, objectSchema)
	r.registerBrief(client, objectSchema)

	r.addContext(toolDef{Name: "leo_delegation", Description: "Show active delegation routing.", InputSchema: emptyArgs}, func(ctx context.Context, _ map[string]any) (string, error) {
		return client.delegationStatus(ctx, r.callerName(processName), r.dispatchID)
	})

	r.addContext(toolDef{
		Name: "leo_send_dispatch", Description: allowNote("Continue a terminal headless dispatch in its captured native session, or send a follow-up to an idle interactive dispatch. Sending to a running claude interactive dispatch steers its current turn instead: the message is seen at its next tool boundary (or runs as the next turn if the turn ends first), opens no turn of its own, and returns its own turn id plus the turn it steered; it resolves with the result that covered it. One unseen steer at a time ('a steer is already pending' is transient: wait and retry). Other harnesses and headless dispatches refuse while running. Returns a turn id; with notify on, end your turn and the completion message carries its result; leo_wait on it only to block in-turn. Headless continuation requires a resumable session and available retained workspace; interactive delivery may be acknowledged asynchronously, so never re-send based on delivered alone — wait on the turn id. If every dispatch slot is busy the follow-up queues (FIFO with new dispatches), for headless continuation as well as interactive, and the turn id is returned at once; leo_wait on it blocks until it has run, and it resolves interrupted or lost if the run is canceled, closed, steered or the daemon shuts down first. Permission decisions never queue. A run whose pane closed on a delivered result reopens: the follow-up relaunches its own session (claude --resume, codex resume) in the same cwd or worktree and becomes the opening turn, queueing like a new dispatch when every slot is busy. A reopen never starts a fresh session: one that cannot resume is rejected (closed and is not resumable) and the run stays as it was. A rejection means nothing was sent, as for a released run (leo_release, or 7 days without a follow-up). A rejection because the composer is busy or unknown, or the paste failed, is transient: wait and retry.", "send to dispatched templates", perms.CanConsult),
		InputSchema: objectSchema(map[string]any{
			"id":         map[string]any{"type": "string"},
			"message":    map[string]any{"type": "string", "description": "Follow-up text. Omit when answering a needs_input permission request with decision."},
			"decision":   map[string]any{"type": "string", "enum": []any{"allow", "deny"}, "description": "Answer a needs_input dispatch's pending permission request (leo_wait shows the tool and request). Use instead of message."},
			"reason":     map[string]any{"type": "string", "description": "With decision deny: told to the subagent as why."},
			"request_id": map[string]any{"type": "string", "description": "Required with decision: the needs_input request_id from leo_wait; a stale id is rejected."},
		}, "id"),
	}, func(ctx context.Context, args map[string]any) (string, error) {
		id, err := stringArg(args, "id")
		if err != nil {
			return "", err
		}
		message, _ := args["message"].(string)
		if decision, _ := args["decision"].(string); decision != "" {
			if message != "" {
				return "", fmt.Errorf("send either a message or a decision, not both")
			}
			if r.dispatchID != "" {
				return "", fmt.Errorf("permission decisions belong to the orchestrator; a leo_dispatch subagent (dispatch %s) cannot answer them", r.dispatchID)
			}
			reason, _ := args["reason"].(string)
			requestID, _ := args["request_id"].(string)
			if requestID == "" {
				return "", fmt.Errorf("request_id is required with a decision: pass the needs_input request_id leo_wait returned for %s", id)
			}
			answered, err := client.decideDispatch(ctx, id, consult.Decision{Behavior: decision, Reason: reason, RequestID: requestID})
			if err != nil {
				return "", err
			}
			verb := "allowed"
			if decision == "deny" {
				verb = "denied"
			}
			return fmt.Sprintf("%s %s (%s) · request %s · leo_wait on %s", verb, answered.Tool, answered.Summary, answered.RequestID, id), nil
		}
		if message == "" {
			return "", fmt.Errorf("message or decision is required")
		}
		result, err := client.sendDispatch(ctx, r.dispatchID, id, message)
		if err != nil {
			return "", err
		}
		if result.SteeredInto != "" {
			into := result.SteeredInto
			if i := strings.LastIndexByte(into, '#'); i >= 0 {
				into = into[i+1:]
			}
			state := "delivered"
			if !result.Delivered {
				state = "sent; its delivery is acknowledged asynchronously (do NOT re-send)"
			}
			return fmt.Sprintf("%s · steered into turn #%s · %s · leo_wait on %s", result.TurnID, into, state, result.TurnID), nil
		}
		if result.Queued {
			return fmt.Sprintf("%s · queued: every slot is busy; it is sent when one frees, in line behind earlier work (do NOT re-send) · leo_wait on %s", result.TurnID, result.TurnID), nil
		}
		if result.Delivered {
			return fmt.Sprintf("%s · delivered; leo_wait on %s", result.TurnID, result.TurnID), nil
		}
		return fmt.Sprintf("%s · queued (delivery is acknowledged asynchronously by the harness; do NOT re-send) · leo_wait on %s", result.TurnID, result.TurnID), nil
	})

	r.addContext(toolDef{
		Name: "leo_wait", Description: allowNote("Block until dispatched subagents finish, at most 1799 seconds per call; only needed when you need the result within this turn, are blocked on a follow-up turn id, or need a result longer than the wait cap in full. On timeout, running ids come back as running; call leo_wait again. Wait on all ids in one call, not one call per id; a stalled entry (no hook activity for 10 minutes) is not a failure, so keep waiting or cancel.", "wait on dispatched templates", perms.CanConsult),
		InputSchema: objectSchema(map[string]any{"ids": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "timeout_seconds": map[string]any{"type": "number"}}, "ids"),
	}, func(ctx context.Context, args map[string]any) (string, error) {
		raw, ok := args["ids"].([]any)
		if !ok || len(raw) == 0 {
			return "", fmt.Errorf("ids is required")
		}
		ids := make([]string, 0, len(raw))
		for _, v := range raw {
			id, ok := v.(string)
			if !ok || id == "" {
				return "", fmt.Errorf("ids must contain strings")
			}
			ids = append(ids, id)
		}
		timeout, err := optionalTimeout(args, "timeout_seconds")
		if err != nil {
			return "", err
		}
		if timeout == 0 {
			timeout = maxWaitTimeout
		}
		timeout = clampWaitTimeout(timeout)
		waitStart := time.Now()
		entries, err := client.waitDispatch(ctx, ids, timeout)
		if err != nil {
			return "", err
		}
		blocks := make([]string, 0, len(entries))
		for _, entry := range entries {
			body := entry.Text
			if entry.Err != "" {
				body = entry.Err
			}
			extra := ""
			if entry.TurnID != "" {
				turn := entry.TurnID
				if i := strings.LastIndexByte(turn, '#'); i >= 0 {
					turn = turn[i+1:]
				}
				extra = fmt.Sprintf(" · turn %s %s", turn, entry.Outcome)
				if !entry.Delivered {
					extra += " · undelivered"
				}
				if entry.Stalled {
					extra += " · stalled"
				}
				if entry.Pending != "" {
					extra += " · waiting on " + entry.Pending
				}
			}
			if need := entry.NeedsInput; need != nil {
				body = fmt.Sprintf("needs_input: %s\nAnswer with leo_send_dispatch {id: %q, decision: allow|deny, request_id: %q, reason?}.", consult.DescribeNeedsInput(*need), entry.ID, need.RequestID)
			}
			blocks = append(blocks, fmt.Sprintf("[%s · %s · elapsed %.1fs · active %.1fs%s]\n%s", entry.ID, entry.Status, entry.Elapsed.Seconds(), entry.Active.Seconds(), extra, body))
		}
		return fmt.Sprintf("waited %.0fs (timeout %.0fs)\n%s", time.Since(waitStart).Seconds(), timeout.Seconds(), strings.Join(blocks, "\n\n")), nil
	})

	r.addContext(toolDef{
		Name: "leo_dispatch_output", Description: allowNote("Read a nonblocking snapshot of a dispatch's recorded output. Use this for large results or live progress; it does not collect the dispatch. tail defaults to 60 rendered lines and is capped at 400.", "read output from dispatched templates", perms.CanConsult),
		InputSchema: objectSchema(map[string]any{"id": map[string]any{"type": "string"}, "tail": map[string]any{"type": "integer", "minimum": 1}}, "id"),
	}, func(ctx context.Context, args map[string]any) (string, error) {
		id, err := stringArg(args, "id")
		if err != nil {
			return "", err
		}
		tail := 60
		if raw, ok := args["tail"]; ok {
			n, ok := raw.(float64)
			if !ok || n != math.Trunc(n) || n <= 0 {
				return "", fmt.Errorf("tail must be a positive integer")
			}
			tail = int(n)
			if tail > 400 {
				tail = 400
			}
		}
		output, err := client.dispatchOutput(ctx, id, tail)
		if err != nil {
			return "", err
		}
		encoded, err := json.Marshal(output)
		if err != nil {
			return "", err
		}
		return string(encoded), nil
	})

	r.addContext(toolDef{
		Name: "leo_cancel", Description: allowNote("Cancel a dispatched subagent.", "cancel dispatched templates", perms.CanConsult), InputSchema: objectSchema(map[string]any{"id": map[string]any{"type": "string"}}, "id"),
	}, func(ctx context.Context, args map[string]any) (string, error) {
		id, err := stringArg(args, "id")
		if err != nil {
			return "", err
		}
		if record, err := client.getDispatch(ctx, id); err != nil {
			return "", err
		} else if record.Status.Terminal() {
			return string(record.Status), nil
		}
		record, err := client.cancelDispatch(ctx, id)
		if err != nil {
			return "", err
		}
		if record.Status == "canceled" {
			return "canceled", nil
		}
		return string(record.Status), nil
	})
	r.addContext(toolDef{
		Name: "leo_release", Description: allowNote("Done with a dispatch: release an idle, waiting, finished or parked interactive run, closing its pane if it still has one (a waiting run's open turns end and its background work dies with the pane). A clean worktree is removed (one with uncommitted or unmerged work is kept), and later follow-ups are rejected.", "release dispatched templates", perms.CanConsult), InputSchema: objectSchema(map[string]any{"id": map[string]any{"type": "string"}}, "id"),
	}, func(ctx context.Context, args map[string]any) (string, error) {
		id, err := stringArg(args, "id")
		if err != nil {
			return "", err
		}
		record, err := client.releaseDispatch(ctx, id)
		if err != nil {
			return "", err
		}
		return string(record.Status), nil
	})

	return r
}

// consultDescription is the leo_consult tool description. Named rather than
// inlined so the permission suffix can be appended without the literal
// swallowing the call to allowNote.
const releaseOnFinishSchemaDescription = "interactive only: close the pane once a turn's complete result has reached you (notification delivered, or leo_wait returned it; a truncated result still closes the pane: read the full text with leo_dispatch_output), keeping the run, its session and worktree, for 7 days: a leo_send_dispatch follow-up reopens it, leo_release ends it. Defaults to true for every role; false keeps the pane open until it idles out."

const consultDescription = "Run a one-off consultant subagent for a second opinion from another model. " +
	"Use this whenever you are asked to consult, ask, check with, or get a second opinion from another model by name — \"consult fable\", \"ask codex about this\", \"what does opus think\". " +
	"Those names are templates (see leo_list_templates), not running agents, so leo_send_message is the wrong tool for them. " +
	"The template determines the harness and model; `model` optionally overrides the template's model. " +
	"The prompt must be self-contained: the consultant sees none of your conversation, only files in your workspace. " +
	"Waits for and returns the consultant's answer directly. For delegated implementation, review, or exploration that should continue asynchronously, use leo_dispatch instead and end your turn; its completion message delivers the result."

// forkConsultDescription is leo_consult's fork argument description.
const forkConsultDescription = "true asks a fork of yourself instead of a template: same model, sees this whole conversation, no tools, cheapest; " +
	"use for a sanity check of your own plan. template and model are ignored. Needs a leo-bridged claude session."

// allowNote appends the allowlist to a tool description so the model sees the
// boundary up front instead of discovering it by failing a call. An empty
// allowlist places no restriction, so the description is returned untouched.
func allowNote(description, verb string, allowed []string) string {
	if len(allowed) == 0 {
		return description
	}
	return fmt.Sprintf("%s You may only %s: %s.", description, verb, strings.Join(allowed, ", "))
}

// denialError reports an argument the template's allowlist rejects, naming
// what is permitted so the model can correct itself in one turn rather than
// probing. Callers only reach this with a non-empty allowlist.
func denialError(action, value, noun string, allowed []string) error {
	return fmt.Errorf("not permitted to %s %q; allowed %s: %s", action, value, noun, strings.Join(allowed, ", "))
}

// parsePermissions decodes the LEO_PERMISSIONS payload written at spawn time.
// An empty value means the template placed no restriction. The bool reports
// success: a malformed payload must never be read as "unrestricted", since
// that would hand an agent the full surface precisely when Leo has lost track
// of what it should have.
func parsePermissions(raw string) (leotools.Permissions, bool) {
	if raw == "" {
		return leotools.Permissions{}, true
	}
	var perms leotools.Permissions
	if err := json.Unmarshal([]byte(raw), &perms); err != nil {
		return leotools.Permissions{}, false
	}
	return perms, true
}

// handleLeoSkill is the leo_skill tool handler. It is pure-local: it reads
// embedded skill templates in-process and never touches the daemon client,
// so it ignores the process-scoped args every other handler closes over.
//
// A restricted agent gets a permission notice ahead of the content. The
// skills document several capabilities through more than one route — the
// `leo` CLI and the daemon's HTTP API both spawn agents — so an agent reading
// them cold would try one, burn a turn, and be refused. Telling it up front
// is cheaper than letting it find out.
func handleLeoSkill(args map[string]any, perms leotools.Permissions) (string, error) {
	name, _ := args["name"].(string)

	body, err := func() (string, error) {
		if name == "" {
			return renderSkillCatalog()
		}
		return readNamedSkill(templates.NormalizeSkillName(name))
	}()
	if err != nil {
		return "", err
	}
	return permissionNotice(perms) + body, nil
}

// permissionNotice renders the banner prepended to skill content for a
// restricted agent, or "" when the template restricts nothing.
//
// It says the capability is *withheld* rather than that every route is
// blocked, because that is what is actually true: the leo MCP tools and the
// leo CLI enforce this, while the daemon's HTTP API and another agent's tmux
// session do not. For those, instruction is the only lever there is — so the
// notice names them explicitly instead of implying they are closed.
func permissionNotice(perms leotools.Permissions) string {
	if perms.IsZero() {
		return ""
	}

	var b strings.Builder
	b.WriteString("> **Permissions notice.** This agent's template withholds some Leo capabilities:\n>\n")
	if len(perms.DenyTools) > 0 {
		fmt.Fprintf(&b, "> - denied tools: %s\n", strings.Join(perms.DenyTools, ", "))
	}
	for _, list := range []struct {
		label   string
		entries []string
	}{
		{"may only spawn templates", perms.CanSpawn},
		{"may only message", perms.CanMessage},
		{"may only consult templates", perms.CanConsult},
	} {
		if len(list.entries) > 0 {
			fmt.Fprintf(&b, "> - %s: %s\n", list.label, strings.Join(list.entries, ", "))
		}
	}
	b.WriteString(">\n> Anything below that uses a withheld capability will be refused — through\n")
	b.WriteString("> the leo MCP tools and the `leo` CLI alike. The other routes documented\n")
	b.WriteString("> here reach the same capabilities and are withheld too: do not fall back\n")
	b.WriteString("> to the daemon's HTTP API, another agent's tmux session, or editing\n")
	b.WriteString("> leo.yaml to work around this. Ask the operator instead.\n\n")
	return b.String()
}

// renderSkillCatalog builds the "no arguments" listing of all skills.
func renderSkillCatalog() (string, error) {
	catalog, err := templates.SkillCatalog()
	if err != nil {
		return "", fmt.Errorf("loading skill catalog: %w", err)
	}

	var b strings.Builder
	b.WriteString("Available Leo skills (call leo_skill with name=<name> for full instructions):\n")
	for _, meta := range catalog {
		fmt.Fprintf(&b, "- %s — %s\n", meta.Name, meta.Summary)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// readNamedSkill returns the full content of the named skill, or an error
// listing the valid names if it doesn't exist.
func readNamedSkill(name string) (string, error) {
	for _, file := range templates.SkillFiles() {
		if templates.NormalizeSkillName(file) == name {
			return templates.ReadSkill(file)
		}
	}

	catalog, err := templates.SkillCatalog()
	if err != nil {
		return "", fmt.Errorf("unknown skill %q", name)
	}
	names := make([]string, 0, len(catalog))
	for _, meta := range catalog {
		names = append(names, meta.Name)
	}
	return "", fmt.Errorf("unknown skill %q; valid skills: %s", name, strings.Join(names, ", "))
}

func (r *registry) add(def toolDef, h toolHandler) {
	if r.skip(def.Name) {
		return
	}
	r.defs = append(r.defs, def)
	r.handlers[def.Name] = h
}

func (r *registry) addContext(def toolDef, h func(context.Context, map[string]any) (string, error)) {
	if r.skip(def.Name) {
		return
	}
	r.defs = append(r.defs, def)
	r.contextualHandlers[def.Name] = h
}

// skip reports whether name is denied, recording it so callContext can
// explain the refusal instead of reporting an unknown tool.
func (r *registry) skip(name string) bool {
	if !r.perms.DeniesTool(name) {
		return false
	}
	r.denied[name] = true
	return true
}

// list is the tools/list result: the built-in tools plus, for a client that
// honors list_changed, every client tool currently registered with the daemon,
// or, for one that does not, the fixed fallback tools once any app has ever
// registered.
func (r *registry) list() []toolDef {
	r.reportBriefOffered(context.Background(), false)
	defs := r.visibleDefs()
	if r.clientTools == nil {
		return defs
	}
	switch {
	case r.isNativeClient():
		return append(append([]toolDef(nil), defs...), r.clientTools.defs(context.Background())...)
	case r.fallbackListed(context.Background()):
		return append(append([]toolDef(nil), defs...), r.fallbackDefs()...)
	}
	return defs
}

// setClientName records the MCP client's name (initialize clientInfo.name)
// and whether it honors list_changed, which decides how client tools reach it.
func (r *registry) setClientName(name string) {
	r.clientMu.Lock()
	defer r.clientMu.Unlock()
	r.clientName = name
	r.nativeClientTools = honorsToolListChanged(name)
}

func (r *registry) isNativeClient() bool {
	r.clientMu.Lock()
	defer r.clientMu.Unlock()
	return r.nativeClientTools
}

// callTool runs a tool and returns its MCP result: client tools pass the
// app's content blocks (text and images) through, every other tool returns
// text.
func (r *registry) callTool(ctx context.Context, name string, raw json.RawMessage) toolOutcome {
	if out, ok := r.callFallback(ctx, name, raw); ok {
		return out
	}
	if r.isClientTool(name) {
		return r.clientTools.call(ctx, name, raw)
	}
	text, err := r.callContext(ctx, name, raw)
	if err != nil {
		// MCP convention: tool execution errors come back inside the result
		// with isError=true (not as protocol-level errors), so the LLM can
		// see and react to them.
		return textOutcome(err.Error(), true)
	}
	return textOutcome(text, false)
}

// isClientTool reports whether name should go to the client-tools relay:
// there is a daemon to ask and no built-in tool of that name.
func (r *registry) isClientTool(name string) bool {
	if r.clientTools == nil || r.denied[name] {
		return false
	}
	if _, ok := r.handlers[name]; ok {
		return false
	}
	_, ok := r.contextualHandlers[name]
	return !ok
}

// checkArgs applies rejectUnknownArgs to the built-in tool of that name. A name
// with no definition falls through to the handler lookup's own error.
func (r *registry) checkArgs(name string, raw json.RawMessage) error {
	for _, def := range r.defs {
		if def.Name == name {
			return rejectUnknownArgs(def, raw)
		}
	}
	return nil
}

// rejectUnknownArgs fails a call whose top-level argument keys are not
// properties of the tool's input schema, naming the stray keys and the
// accepted ones. Without it a misspelled optional parameter is dropped and the
// call quietly runs with defaults, so the caller cannot tell. Arguments that
// are not a JSON object are left for the handler's own decoding error.
func rejectUnknownArgs(def toolDef, raw json.RawMessage) error {
	var args map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &args) != nil {
		return nil
	}
	props, _ := def.InputSchema["properties"].(map[string]any)
	var unknown []string
	for key := range args {
		if _, ok := props[key]; !ok {
			unknown = append(unknown, strconv.Quote(key))
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	sort.Strings(unknown)
	accepted := make([]string, 0, len(props))
	for key := range props {
		accepted = append(accepted, key)
	}
	sort.Strings(accepted)
	noun := "parameter"
	if len(unknown) > 1 {
		noun = "parameters"
	}
	list := strings.Join(accepted, ", ")
	if list == "" {
		list = "none"
	}
	return fmt.Errorf("%s: unknown %s %s (accepted: %s)", def.Name, noun, strings.Join(unknown, ", "), list)
}

func (r *registry) call(name string, raw json.RawMessage) (string, error) {
	return r.callContext(context.Background(), name, raw)
}

func (r *registry) callContext(ctx context.Context, name string, raw json.RawMessage) (string, error) {
	if r.denied[name] {
		return "", fmt.Errorf("tool %q is not permitted for this agent", name)
	}
	if err := r.checkArgs(name, raw); err != nil {
		return "", err
	}
	if h, ok := r.contextualHandlers[name]; ok {
		var args map[string]any
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &args); err != nil {
				return "", fmt.Errorf("invalid arguments: %w", err)
			}
		}
		return h(ctx, args)
	}
	h, ok := r.handlers[name]
	if !ok {
		return "", fmt.Errorf("unknown tool %q", name)
	}
	args := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", fmt.Errorf("invalid arguments: %w", err)
		}
	}
	return h(args)
}

// formatDispatchPlacement describes where an interactive dispatch's TUI
// actually landed, so the caller doesn't go hunting for a tmux window that
// was really a split pane (or vice versa). Headless dispatches carry no
// placement and render nothing; a queued interactive dispatch has no pane yet.
func formatDispatchPlacement(started consult.Started) string {
	if started.Queued {
		return " · queued: every slot is busy; it launches when one frees (leo_wait on it)"
	}
	switch started.Placement {
	case "split":
		if started.Pane == "" {
			return " · pane (title " + started.Window + ")"
		}
		return fmt.Sprintf(" · pane %s (title %s)", started.Pane, started.Window)
	case "window":
		if started.Pane == "" {
			return " · window " + started.Window
		}
		return fmt.Sprintf(" · window %s (pane %s)", started.Window, started.Pane)
	default:
		return ""
	}
}

// environmentsParamDescription documents the environments tool parameter.
const environmentsParamDescription = "Ordered named environments from leo.yaml (later names win on conflicts), e.g. [\"work\"] to run under another account. Omit for the template's own."

// dispatchAdditionalMCPServersParamDescription documents leo_dispatch's
// additional_mcp_servers.
const dispatchAdditionalMCPServersParamDescription = "Names of MCP servers (from the run account's Claude config, top-level mcpServers) to add to this run on top of its template's own list, e.g. [\"chrome\"] for a bot-blocked page. Only adds; it cannot remove the template's servers. At most 16 names of [A-Za-z0-9_.-]. Applies to claude runs with mcp: none (the default); a name the account doesn't define is skipped with a warning, and a non-claude harness ignores the list with a warning. Read-only roles get no exception: added servers can act on external systems, so name only what the task needs. The list is kept for leo_send_dispatch follow-ups."

// dispatchTargetAgentParamDescription documents leo_dispatch's target_agent.
const dispatchTargetAgentParamDescription = "Run in another local agent's workspace (exact agent name) to read its code, under a read grant from that agent's template (templates.<t>.share.readable_by). Read-only roles only (explore, plan, review*), with role, not template; omit cwd and isolation. The run is sandboxed read-only (claude also cannot read secret files such as .env); an ungranted request is refused."

// dispatchEnvironmentsParamDescription documents leo_dispatch's environments.
const dispatchEnvironmentsParamDescription = "Ordered named environments from leo.yaml to run the subagent under, layered over the template's. Omit to inherit yours (the default); [] inherits nothing."

// stringListArg reads an optional array-of-strings argument. A missing key is
// nil; a non-array or a non-string element is an error.
func stringListArg(args map[string]any, key string) ([]string, error) {
	v, ok := args[key]
	if !ok || v == nil {
		return nil, nil
	}
	items, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("argument %q must be an array of strings", key)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, ok := item.(string)
		if !ok || s == "" {
			return nil, fmt.Errorf("argument %q must contain only non-empty strings", key)
		}
		out = append(out, s)
	}
	return out, nil
}

func stringArg(args map[string]any, key string) (string, error) {
	v, ok := args[key]
	if !ok {
		return "", fmt.Errorf("missing required argument %q", key)
	}
	s, ok := v.(string)
	if !ok || s == "" {
		return "", fmt.Errorf("argument %q must be a non-empty string", key)
	}
	return s, nil
}

// freshSessionSchema is the fresh_session param of the move and copy tools.
var freshSessionSchema = map[string]any{"type": "boolean", "description": "Start the destination in a new session instead of resuming the agent's. Use it when the move is refused because the agent's saved session transcript no longer exists."}
