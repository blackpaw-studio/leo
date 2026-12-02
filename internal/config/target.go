package config

import (
	"fmt"
	"sort"
)

// TargetKind says how a persistent task's target agent was chosen.
type TargetKind int

const (
	// TargetTemplate: the task names a `template:`; the agent is that template's.
	TargetTemplate TargetKind = iota
	// TargetImplicit: neither template nor owner; the agent is named after the
	// task and spawned from a TemplateConfig synthesized from the task.
	TargetImplicit
	// TargetOwner: `owner:` names an existing agent the task runs inside. It is
	// resumed if stopped and never spawned.
	TargetOwner
)

// TaskTarget is the resolved delivery target of a persistent task.
type TaskTarget struct {
	// Agent is the agent name prompts are delivered to.
	Agent string
	// Template is the agent's effective TemplateConfig: the template's own for
	// TargetTemplate, synthesized from the task for TargetImplicit, and zero for
	// TargetOwner (the agent already exists and keeps its own wiring).
	Template TemplateConfig
	Kind     TargetKind
}

// ResolveTaskTarget returns the agent a persistent task delivers its prompts
// to. When the task names a `template:`, the target is that template's agent
// (TargetTemplate); an `owner:` alongside it must equal the template name.
// With no template but an `owner:`, the target is that existing agent
// (TargetOwner). Otherwise the target is implicit: an agent named after the
// task itself, backed by a TemplateConfig synthesized from the task's own
// fields (TargetImplicit). Returns an error for unknown tasks, non-persistent
// tasks, a `template:` referencing a template that does not exist, or an
// owner that contradicts the template.
func (c *Config) ResolveTaskTarget(taskName string) (TaskTarget, error) {
	task, ok := c.Tasks[taskName]
	if !ok {
		return TaskTarget{}, fmt.Errorf("task %q not found", taskName)
	}
	if task.Runtime != "persistent" {
		return TaskTarget{}, fmt.Errorf("task %q is not runtime: persistent", taskName)
	}

	if task.Template == "" {
		if task.Owner != "" {
			return TaskTarget{Agent: task.Owner, Kind: TargetOwner}, nil
		}
		return TaskTarget{Agent: taskName, Kind: TargetImplicit, Template: TemplateConfig{
			Workspace:      task.Workspace,
			Model:          task.Model,
			Channels:       task.Channels,
			DevChannels:    task.DevChannels,
			Harness:        task.Harness,
			HarnessOptions: task.HarnessOptions,
			Env:            task.Env,
			Environments:   task.Environments,
		}}, nil
	}

	if task.Owner != "" && task.Owner != task.Template {
		return TaskTarget{}, fmt.Errorf("task %q: owner %q does not match template %q (a persistent task runs in its template's agent)", taskName, task.Owner, task.Template)
	}
	tmpl, ok := c.Templates[task.Template]
	if !ok {
		if err := c.invalidEntry(KindTemplate, task.Template); err != nil {
			return TaskTarget{}, fmt.Errorf("task %q: %w", taskName, err)
		}
		return TaskTarget{}, fmt.Errorf("task %q references templates.%s which is not defined", taskName, task.Template)
	}
	return TaskTarget{Agent: task.Template, Template: tmpl, Kind: TargetTemplate}, nil
}

// channelSubset reports whether every element of want appears in have.
// Returns (missing, false) when an element of want is absent from have.
// Returns ("", true) when want is empty or fully covered.
func channelSubset(want, have []string) (string, bool) {
	set := make(map[string]struct{}, len(have))
	for _, c := range have {
		set[c] = struct{}{}
	}
	for _, c := range want {
		if _, ok := set[c]; !ok {
			return c, false
		}
	}
	return "", true
}

// TaskOwnerTargetWarnings lists the fields of owner-targeted persistent tasks
// that have no effect on targeting: the owner agent already exists and keeps
// its own workspace, model, harness and environment. channels/dev_channels
// still shape the delivery footer, but they are not checked against the owner
// agent's plugins (its channels are runtime state, not config). Output is
// sorted by task, then in field order.
func (c *Config) TaskOwnerTargetWarnings() []string {
	names := make([]string, 0, len(c.Tasks))
	for name := range c.Tasks {
		names = append(names, name)
	}
	sort.Strings(names)

	var warnings []string
	for _, name := range names {
		task := c.Tasks[name]
		if task.Runtime != "persistent" || task.Template != "" || task.Owner == "" {
			continue
		}
		ignored := func(field string, set bool) {
			if set {
				warnings = append(warnings, fmt.Sprintf("tasks.%s.%s is ignored for targeting: owner agent %s uses its own", name, field, task.Owner))
			}
		}
		unchecked := func(field string, set bool) {
			if set {
				warnings = append(warnings, fmt.Sprintf("tasks.%s.%s is not checked against owner agent %s's plugins", name, field, task.Owner))
			}
		}
		ignored("workspace", task.Workspace != "")
		ignored("model", task.Model != "")
		ignored("harness", task.Harness != "")
		ignored("harness_options", len(task.HarnessOptions) > 0)
		ignored("env", len(task.Env) > 0)
		ignored("environments", len(task.Environments) > 0)
		unchecked("channels", len(task.Channels) > 0)
		unchecked("dev_channels", len(task.DevChannels) > 0)
	}
	return warnings
}
