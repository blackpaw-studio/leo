package daemon

import (
	"context"
	"errors"
	"fmt"

	"github.com/blackpaw-studio/leo/internal/agent"
	"github.com/blackpaw-studio/leo/internal/config"
)

// EnsureSpec describes the agent target an invocation must be delivered to.
// Name is both the router's FIFO queue key and the agent name; Template is
// the effective TemplateConfig to spawn from if the agent does not exist yet
// — resolved once by config.ResolveTaskTarget for both explicit (`template:`)
// and implicit (synthesized from the task's own fields) tasks, so Ensure
// itself does not need to re-resolve config. TemplateName and Implicit are
// carried through for diagnostics/logging only; Ensure's own logic does not
// branch on them because Template already holds the right config either way.
type EnsureSpec struct {
	Name         string
	TemplateName string
	Template     config.TemplateConfig
	Implicit     bool
	// MustExist marks an owner target (`owner:` on a persistent task): the
	// agent must already exist. Ensure resumes it when dormant — including an
	// operator-stopped one, since the task names it explicitly — and fails
	// rather than ever spawning it.
	MustExist bool
	// Task is the persistent task being delivered, for diagnostics only.
	Task string
}

// EnsureAgentManager is the narrow view of agent.Manager the ensurer needs.
// Defined here (rather than depending on the broader daemon.AgentManager
// socket-handler interface) so tests exercise Ensure against a tiny fake
// instead of standing up a full agent.Manager.
type EnsureAgentManager interface {
	// Live reports whether name is a currently running (supervised) agent.
	Live(name string) bool
	// Stopped reports whether name has a persisted, dormant record — of any
	// WakeOnMessage value.
	Stopped(name string) bool
	// MovedErr returns the refusal for an agent moved to another host
	// (an *agent.MovedError), nil otherwise.
	MovedErr(name string) error
	// Wakeable reports whether name has a persisted, dormant record with
	// WakeOnMessage=true — the only dormant agents an inbound message is
	// allowed to auto-start.
	Wakeable(name string) bool
	// Start clears a dormant agent's flags and respawns it, rejoining its
	// prior session.
	Start(name string) error
	// Known reports whether the manager knows name in some state other than
	// live or dormant — listed by the supervisor (restoring, crash backoff) or
	// persisted without being stopped — and that state's status.
	Known(name string) (status string, ok bool)
	// SpawnFromTemplate spawns a repo-less agent named `name` directly from
	// an already-resolved TemplateConfig.
	SpawnFromTemplate(ctx context.Context, name string, tmpl config.TemplateConfig) (agent.Record, error)
}

// AgentEnsurer makes sure an agent target is injectable — running, or made
// so — before the session router injects a prompt into it.
type AgentEnsurer interface {
	Ensure(ctx context.Context, spec EnsureSpec) error
}

// managerEnsurer implements AgentEnsurer over the narrow EnsureAgentManager
// view of agent.Manager.
type managerEnsurer struct {
	mgr EnsureAgentManager
}

// NewAgentEnsurer constructs an AgentEnsurer backed by mgr (in production,
// *agent.Manager; tests pass a fake satisfying EnsureAgentManager).
func NewAgentEnsurer(mgr EnsureAgentManager) AgentEnsurer {
	return &managerEnsurer{mgr: mgr}
}

// Ensure guarantees spec.Name is injectable: a no-op when already live, Start
// when dormant with WakeOnMessage=true, and a spawn from spec.Template when
// there is no record at all. A dormant record with WakeOnMessage=false (an
// operator-initiated stop) is deliberately refused rather than woken or
// respawned over — the whole point of WakeOnMessage is that an inbound
// message must not resurrect an agent someone shut down on purpose.
func (e *managerEnsurer) Ensure(ctx context.Context, spec EnsureSpec) error {
	if e.mgr.Live(spec.Name) {
		return nil
	}
	if err := e.mgr.MovedErr(spec.Name); err != nil {
		var moved *agent.MovedError
		if errors.As(err, &moved) {
			return fmt.Errorf("agent %q moved to %s; task delivery refused on this host: %w", spec.Name, moved.To, err)
		}
		return err
	}
	if spec.MustExist {
		return e.ensureExisting(spec)
	}
	if e.mgr.Wakeable(spec.Name) {
		if err := e.mgr.Start(spec.Name); err != nil {
			return fmt.Errorf("starting agent %q: %w", spec.Name, err)
		}
		return nil
	}
	if e.mgr.Stopped(spec.Name) {
		return fmt.Errorf("agent %q is stopped and not configured to wake on message; start it explicitly first", spec.Name)
	}
	rec, err := e.mgr.SpawnFromTemplate(ctx, spec.Name, spec.Template)
	if err != nil {
		return fmt.Errorf("spawning agent %q: %w", spec.Name, err)
	}
	if rec.Name != spec.Name {
		return fmt.Errorf("ensure %q: spawn produced agent %q (name collision); cannot deliver", spec.Name, rec.Name)
	}
	return nil
}

// ensureExisting is Ensure's owner-target mode: resume a dormant agent, never
// spawn one. Live agents and moved agents are handled by the caller.
func (e *managerEnsurer) ensureExisting(spec EnsureSpec) error {
	if !e.mgr.Stopped(spec.Name) {
		if status, known := e.mgr.Known(spec.Name); known {
			return fmt.Errorf("persistent task %q: owner agent %q is not running (status %s)", spec.Task, spec.Name, status)
		}
		return fmt.Errorf("persistent task %q: owner agent %q does not exist", spec.Task, spec.Name)
	}
	if err := e.mgr.Start(spec.Name); err != nil {
		return fmt.Errorf("starting owner agent %q: %w", spec.Name, err)
	}
	return nil
}
