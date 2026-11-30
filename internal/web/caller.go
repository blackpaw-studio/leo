package web

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/blackpaw-studio/leo/internal/agent"
	"github.com/blackpaw-studio/leo/internal/tmux"
)

var canonicalPaneID = regexp.MustCompile(`^%[0-9]+$`)

type dispatchCaller struct{ PaneID, SessionID, WindowID, Harness string }

func (s *Server) resolveDispatchCaller(caller, pane, parentDispatchID string) (dispatchCaller, error) {
	session := ""
	if caller != "" && s.processes != nil {
		state, ok := s.processes.States()[caller]
		if ok && (state.Status == "running" || state.Status == "starting") {
			session = agent.SessionName(caller)
		}
	}
	if pane == "" && session != "" {
		out, err := s.execCommand(s.tmuxPath(), tmux.Args("show-options", "-t", tmux.Target(session)+":", "-v", "@leo_primary_pane")...).Output()
		if err != nil {
			return dispatchCaller{}, nil
		}
		pane = strings.TrimSpace(string(out))
	}
	// Agent shells no longer carry TMUX_PANE, so a nested dispatch arrives with
	// only its parent's id; the parent's recorded pane is the caller.
	derived := false
	if pane == "" && session == "" {
		pane = s.parentDispatchPane(parentDispatchID)
		derived = pane != ""
	}
	if pane == "" {
		return dispatchCaller{}, nil
	}
	if !canonicalPaneID.MatchString(pane) {
		return dispatchCaller{}, fmt.Errorf("caller_pane_id %q must be a canonical %%N pane id", pane)
	}
	out, err := s.execCommand(s.tmuxPath(), tmux.Args("display-message", "-p", "-t", pane, "#{session_name} #{session_id} #{window_id}")...).Output()
	if err != nil {
		if derived {
			// Not caller-asserted: a parent pane that has closed means a
			// background launch, not a rejected dispatch.
			return dispatchCaller{}, nil
		}
		return dispatchCaller{}, fmt.Errorf("caller_pane_id %q is not a live pane", pane)
	}
	fields := strings.Fields(string(out))
	if len(fields) != 2 && len(fields) != 3 {
		return dispatchCaller{}, fmt.Errorf("caller_pane_id %q returned invalid tmux identity", pane)
	}
	if session != "" && fields[0] != session {
		return dispatchCaller{}, fmt.Errorf("caller_pane_id %q does not belong to caller session %q", pane, session)
	}
	harness := ""
	if caller != "" {
		if s.resolveHandle != nil {
			harness, _, _ = s.resolveHandle(caller)
		}
		if harness == "" && s.agentSvc != nil {
			harness, _, _ = s.agentSvc.ResolveHandle(caller)
		}
		if harness == "" && session != "" {
			harness = "claude"
		}
	}
	if harness == "" {
		harness = s.parentDispatchHarness(parentDispatchID, pane)
	}
	if harness == "" {
		harness = s.paneHarness(pane)
	}
	windowID := ""
	if len(fields) == 3 {
		windowID = fields[2]
	}
	return dispatchCaller{PaneID: pane, SessionID: fields[1], WindowID: windowID, Harness: harness}, nil
}

// parentDispatchPane is the pane a parent dispatch recorded, or "" when the
// parent is unknown or headless.
func (s *Server) parentDispatchPane(parentDispatchID string) string {
	if parentDispatchID == "" || s.consults == nil {
		return ""
	}
	parent, err := s.consults.Get(parentDispatchID)
	if err != nil {
		return ""
	}
	return parent.PaneID
}

// parentDispatchHarness names the harness of the dispatch that owns pane. A
// nested dispatch's caller is that dispatch: it has no agent name, and its
// pane's process name is not reliably the harness, so the parent's record is
// the authority. A parent that does not own the pane is not trusted.
func (s *Server) parentDispatchHarness(parentDispatchID, pane string) string {
	if parentDispatchID == "" || s.consults == nil {
		return ""
	}
	parent, err := s.consults.Get(parentDispatchID)
	if err != nil || parent.PaneID != pane {
		return ""
	}
	return parent.Harness
}

// paneHarness names the harness a pane runs from its foreground process, or
// "" when that is no harness leo knows.
func (s *Server) paneHarness(pane string) string {
	command, err := s.execCommand(s.tmuxPath(), tmux.Args("display-message", "-p", "-t", pane, "#{pane_current_command}")...).Output()
	if err != nil {
		return ""
	}
	switch name := strings.ToLower(filepath.Base(strings.TrimSpace(string(command)))); name {
	case "claude", "codex", "opencode", "antigravity":
		return name
	case "node":
		// pi runs as node: tmux reports the executable, while the process
		// title pi sets shows in ps comm. Any other node program is no harness.
		if s.paneProcessComm(pane) == "pi" {
			return "pi"
		}
	}
	return ""
}

// paneProcessComm is the ps comm of pane's process, or "".
func (s *Server) paneProcessComm(pane string) string {
	pid, err := s.execCommand(s.tmuxPath(), tmux.Args("display-message", "-p", "-t", pane, "#{pane_pid}")...).Output()
	if err != nil {
		return ""
	}
	p := strings.TrimSpace(string(pid))
	if _, err := strconv.Atoi(p); err != nil {
		return ""
	}
	comm, err := s.execCommand("ps", "-o", "comm=", "-p", p).Output()
	if err != nil {
		return ""
	}
	return filepath.Base(strings.TrimSpace(string(comm)))
}
