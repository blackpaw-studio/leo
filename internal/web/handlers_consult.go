package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/blackpaw-studio/leo/internal/agent"

	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/consult"
)

// handleAPIDispatch starts a subagent (interactive unless the request asks
// for headless) without tying its lifetime to
// the request. Unlike consult, callers must state the target workspace.
func (s *Server) handleAPIDispatch(w http.ResponseWriter, r *http.Request) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	var req struct {
		From, Template, Role, Model, Effort, Prompt, Cwd, Name string
		ExpectTemplate                                         string       `json:"expect_template"`
		Mode                                                   consult.Mode `json:"mode"`
		TimeoutSeconds                                         *float64     `json:"timeout_seconds"`
		Notify                                                 *bool        `json:"notify"`
		ReleaseOnFinish                                        *bool        `json:"release_on_finish"`
		Isolation                                              string       `json:"isolation"`
		CallerPaneID                                           string       `json:"caller_pane_id"`
		CallerBridgeKey                                        string       `json:"caller_bridge_key"`
		ParentDispatchID                                       string       `json:"parent_dispatch_id"`
		// TargetAgent runs a read-only role in that agent's workspace under
		// a read grant; the workspace is the cwd, so cwd must be omitted.
		TargetAgent string `json:"target_agent"`
		// Environments overrides the inherited environment layer: absent or
		// null inherits, [] inherits nothing.
		Environments []string `json:"environments"`
		// AdditionalMCPServers adds account MCP servers to the template's
		// own list for this dispatch (see docs/configuration/dispatches.md).
		AdditionalMCPServers []string `json:"additional_mcp_servers"`
	}
	if err := decodeDispatchJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: fmt.Sprintf("invalid request: %v", err)})
		return
	}
	additionalMCP, err := consult.NormalizeAdditionalMCPServers(req.AdditionalMCPServers)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: fmt.Sprintf("invalid additional_mcp_servers: %v", err)})
		return
	}
	if req.Cwd == "" && req.TargetAgent == "" {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: "cwd is required"})
		return
	}
	if (req.Template == "" && req.Role == "") || (req.Template != "" && req.Role != "") {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: "exactly one of template or role is required"})
		return
	}
	if req.Prompt == "" {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: "prompt is required"})
		return
	}
	if req.CallerBridgeKey != "" && !config.ValidName(req.CallerBridgeKey) {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: "invalid caller_bridge_key"})
		return
	}
	if req.ParentDispatchID != "" && !consult.ValidDispatchID(req.ParentDispatchID) {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: "invalid parent_dispatch_id"})
		return
	}
	cfg, err := s.loadConfig()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiResponse{Error: fmt.Sprintf("loading config: %v", err)})
		return
	}
	profile, err := s.effectiveProfile(cfg, req.From, req.ParentDispatchID)
	if err != nil {
		writeJSON(w, dispatchStartStatus(err), apiResponse{Error: err.Error()})
		return
	}
	if req.Role != "" {
		resolved, err := cfg.ResolveRole(profile, req.Role)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, apiResponse{Error: err.Error()})
			return
		}
		if req.ExpectTemplate != "" && req.ExpectTemplate != resolved.Template {
			writeJSON(w, http.StatusConflict, apiResponse{Error: s.expectTemplateConflict(cfg, req.From, req.ParentDispatchID)})
			return
		}
		resolved = resolved.WithOverrides(req.Model, req.Effort)
		req.Template, req.Model, req.Effort, profile = resolved.Template, resolved.Model, resolved.Effort, resolved.Profile
	}
	timeout, err := dispatchTimeout(req.TimeoutSeconds, r.URL.Query().Get("timeout_seconds"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: err.Error()})
		return
	}
	mode, modeNote := req.Mode, ""
	if mode == "" {
		mode, modeNote = s.defaultDispatchMode(cfg, req.Template)
	}
	if mode != consult.ModeHeadless && mode != consult.ModeInteractive {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: "mode must be headless or interactive"})
		return
	}
	caller, err := s.resolveDispatchCaller(req.From, req.CallerPaneID, req.ParentDispatchID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: err.Error()})
		return
	}
	dispatchReq := consult.Request{Caller: req.From, Template: req.Template, Model: req.Model, Effort: req.Effort, Role: req.Role, Profile: profile, Prompt: req.Prompt, Cwd: req.Cwd, Name: req.Name, Timeout: timeout, Mode: mode, Notify: req.Notify, ReleaseOnFinish: req.ReleaseOnFinish, Isolation: req.Isolation, CallerPaneID: caller.PaneID, CallerSessionID: caller.SessionID, CallerWindowID: caller.WindowID, CallerHarness: caller.Harness, CallerBridgeKey: req.CallerBridgeKey, CallerBridgeLaunch: s.bridgeLaunchID(req.CallerBridgeKey), ParentDispatchID: req.ParentDispatchID, Environments: req.Environments, AdditionalMCPServers: additionalMCP, CallerEnvironments: s.callerEnvironments(cfg, req.From), TargetAgent: req.TargetAgent}
	started, err := s.consults.Start(r.Context(), cfg, dispatchReq)
	var validationErr *consult.ValidationError
	if err != nil && req.Mode == "" && mode == consult.ModeInteractive && !errors.As(err, &validationErr) && !errors.Is(err, context.Canceled) {
		// The omitted-mode default must never be worse than headless was: a
		// launch that fails at runtime (tmux up but unusable) retries without a TUI.
		interactiveErr := err
		mode, modeNote = consult.ModeHeadless, fmt.Sprintf("ran headless: interactive launch failed: %v", interactiveErr)
		dispatchReq.Mode = mode
		if started, err = s.consults.Start(r.Context(), cfg, dispatchReq); err != nil {
			err = fmt.Errorf("%w (after interactive launch failed: %v)", err, interactiveErr)
		}
	}
	if err != nil {
		status := http.StatusInternalServerError
		if errors.As(err, &validationErr) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, apiResponse{Error: err.Error()})
		return
	}
	started.Mode, started.Note = mode, modeNote
	writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: started})
}

func (s *Server) handleAPIDelegation(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.loadConfig()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiResponse{Error: fmt.Sprintf("loading config: %v", err)})
		return
	}
	profile, ok := s.queryProfile(w, r, cfg)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: config.RenderDelegationStatus(cfg, profile)})
}

// queryProfile is the effective profile for the optional `from` and
// `parent_dispatch_id` query parameters, the same one a dispatch from that
// caller would route under. With neither it is the active profile. It writes
// the error response and reports false when the parent is malformed or
// unverifiable.
func (s *Server) queryProfile(w http.ResponseWriter, r *http.Request, cfg *config.Config) (string, bool) {
	parentID := r.URL.Query().Get("parent_dispatch_id")
	if parentID != "" && !consult.ValidDispatchID(parentID) {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: "invalid parent_dispatch_id"})
		return "", false
	}
	profile, err := s.effectiveProfile(cfg, r.URL.Query().Get("from"), parentID)
	if err != nil {
		writeJSON(w, dispatchStartStatus(err), apiResponse{Error: err.Error()})
		return "", false
	}
	return profile, true
}

func (s *Server) handleAPIDelegationResolve(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.loadConfig()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiResponse{Error: fmt.Sprintf("loading config: %v", err)})
		return
	}
	role := r.URL.Query().Get("role")
	if role == "" {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: "role is required"})
		return
	}
	profile, ok := s.queryProfile(w, r, cfg)
	if !ok {
		return
	}
	resolved, err := cfg.ResolveRole(profile, role)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: resolved})
}

func (s *Server) handleAPIDispatchSend(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Message   string `json:"message"`
		Decision  string `json:"decision"`
		Reason    string `json:"reason"`
		RequestID string `json:"request_id"`
		// ParentDispatchID is the sending dispatch (its LEO_DISPATCH_ID), if
		// any; a dispatch inside a read-only tree may only drive read-only
		// dispatches.
		ParentDispatchID string `json:"parent_dispatch_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: fmt.Sprintf("invalid request: %v", err)})
		return
	}
	if req.ParentDispatchID != "" && !consult.ValidDispatchID(req.ParentDispatchID) {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: "invalid parent_dispatch_id"})
		return
	}
	if err := s.consults.CheckSendAllowed(req.ParentDispatchID, r.PathValue("id")); err != nil {
		s.writeDispatchSendConflict(w, r.PathValue("id"), err)
		return
	}
	if req.Decision != "" {
		if req.Message != "" {
			writeJSON(w, http.StatusBadRequest, apiResponse{Error: "send either a message or a decision, not both"})
			return
		}
		answered, err := s.consults.Decide(r.PathValue("id"), consult.Decision{Behavior: req.Decision, Reason: req.Reason, RequestID: req.RequestID})
		if err != nil {
			s.writeDispatchSendConflict(w, r.PathValue("id"), err)
			return
		}
		writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: answered})
		return
	}
	cfg, cfgErr := s.loadConfig()
	if cfgErr != nil {
		writeJSON(w, http.StatusInternalServerError, apiResponse{Error: fmt.Sprintf("loading config: %v", cfgErr)})
		return
	}
	result, err := s.consults.SendWithConfig(r.Context(), cfg, r.PathValue("id"), req.Message)
	if err != nil {
		s.writeDispatchSendConflict(w, r.PathValue("id"), err)
		return
	}
	writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: result})
}

// writeDispatchSendConflict reports a refused send or decision. Refusals are
// ordinary state conflicts: callers need both the reason and current state
// without treating the daemon as unavailable.
func (s *Server) writeDispatchSendConflict(w http.ResponseWriter, id string, err error) {
	status := "unknown"
	if rec, getErr := s.consults.Get(id); getErr == nil {
		status = string(rec.Status)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusConflict)
	_ = json.NewEncoder(w).Encode(struct {
		Error  string `json:"error"`
		Status string `json:"status"`
	}{err.Error(), status})
}

func (s *Server) handleAPIDispatchReport(w http.ResponseWriter, r *http.Request) {
	var report consult.HookReport
	if err := decodeDispatchJSON(r, &report); err != nil {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: fmt.Sprintf("invalid request: %v", err)})
		return
	}
	id := r.PathValue("id")
	if s.dispatchBridge != nil && s.dispatchBridge.BridgeOwnsReports(id) && !consult.IsToolActivityReport(report.Payload) {
		// The bridge reports the same moments as these shell hooks (see
		// consult.TmuxInteractiveRuntime.DispatchBridgeSubscriber); applying
		// both would double every turn. Acknowledge so the hook stops. Tool
		// events are exempt: the bridge does not translate them, and they
		// are activity only, so applying them doubles nothing. A Stop's task
		// list still prunes the dispatch's tracked background tasks: the mod
		// may never see the Stop hook, so that list is the only authoritative
		// one.
		if err := s.consults.ReportSupersededStop(id, report); err != nil {
			writeJSON(w, http.StatusInternalServerError, apiResponse{Error: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: map[string]bool{"accepted": true, "superseded_by_bridge": true}})
		return
	}
	// Reports intentionally acknowledge unknown, duplicate, and terminal runs
	// so hook retries stop. Dispatcher.Report only returns transport errors.
	if err := s.consults.Report(id, report); err != nil {
		writeJSON(w, http.StatusInternalServerError, apiResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: map[string]bool{"accepted": true}})
}

func decodeDispatchJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("multiple JSON values")
		}
		return err
	}
	return nil
}

func dispatchTimeout(jsonSeconds *float64, querySeconds string) (time.Duration, error) {
	seconds := jsonSeconds
	if querySeconds != "" {
		parsed, err := strconv.ParseFloat(querySeconds, 64)
		if err != nil {
			return 0, fmt.Errorf("timeout_seconds must be a non-negative number of seconds")
		}
		seconds = &parsed
	}
	if seconds == nil {
		return 0, nil
	}
	if *seconds < 0 || math.IsNaN(*seconds) || math.IsInf(*seconds, 0) || *seconds > float64(time.Duration(1<<63-1))/float64(time.Second) {
		return 0, fmt.Errorf("timeout_seconds must be a non-negative number of seconds")
	}
	return time.Duration(*seconds * float64(time.Second)), nil
}

func (s *Server) handleAPIDispatchGet(w http.ResponseWriter, r *http.Request) {
	record, err := s.consults.Get(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, apiResponse{Error: err.Error()})
		return
	}
	record = s.consults.Collect(record)
	writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: record})
}

func (s *Server) handleAPIDispatchWait(w http.ResponseWriter, r *http.Request) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	ids := r.URL.Query()["id"]
	if len(ids) == 0 {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: "at least one id is required"})
		return
	}
	timeout := consult.RunTimeout
	if raw := r.URL.Query().Get("timeout"); raw != "" {
		seconds, err := strconv.ParseFloat(raw, 64)
		if err != nil || seconds < 0 {
			writeJSON(w, http.StatusBadRequest, apiResponse{Error: "timeout must be a non-negative number of seconds"})
			return
		}
		timeout = time.Duration(seconds * float64(time.Second))
	}
	// A release_on_finish run's pane closes only once its result was written.
	_ = s.consults.WaitAndClose(r.Context(), ids, timeout, func(entries []consult.Entry) error {
		return encodeJSON(w, http.StatusOK, apiResponse{OK: true, Data: entries})
	})
}

func (s *Server) handleAPIDispatchCancel(w http.ResponseWriter, r *http.Request) {
	record, err := s.consults.Cancel(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, apiResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: record})
}

func (s *Server) handleAPIDispatchRelease(w http.ResponseWriter, r *http.Request) {
	record, err := s.consults.Release(r.PathValue("id"))
	if err != nil {
		status := http.StatusConflict
		if strings.Contains(err.Error(), "unknown dispatch") {
			status = http.StatusNotFound
		}
		writeJSON(w, status, apiResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: record})
}

// handleAPIConsult runs a one-off consultant and returns its answer directly.
//
// POST /api/consult {"from":"...", "template":"...", "model":"...", "prompt":"..."}
func (s *Server) handleAPIConsult(w http.ResponseWriter, r *http.Request) {
	// Consults legitimately outlive the server-wide 30-second WriteTimeout.
	// The consultant's own deadline (consult.RunTimeout) stays authoritative.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})

	var req struct {
		From     string `json:"from"`
		Template string `json:"template"`
		Model    string `json:"model,omitempty"`
		Prompt   string `json:"prompt"`
		// ParentDispatchID is the calling dispatch (its LEO_DISPATCH_ID), if
		// any; the consult is filed and bounded under it.
		ParentDispatchID string `json:"parent_dispatch_id,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: fmt.Sprintf("invalid request: %v", err)})
		return
	}
	if req.Template == "" || req.Prompt == "" {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: "template and prompt are required"})
		return
	}
	if req.ParentDispatchID != "" && !consult.ValidDispatchID(req.ParentDispatchID) {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: "invalid parent_dispatch_id"})
		return
	}

	cfg, err := s.loadConfig()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiResponse{Error: fmt.Sprintf("loading config: %v", err)})
		return
	}

	// A supervised caller contributes its workspace. Other callers are valid
	// too; an empty workspace makes the consultant inherit the daemon cwd.
	workspace := ""
	if req.From != "" && s.agentSvc != nil {
		if rec, err := s.agentSvc.Resolve(req.From); err == nil {
			workspace = rec.Workspace
		}
	}
	if workspace == "" {
		workspace, _ = os.Getwd()
	}

	result, err := s.consults.Consult(r.Context(), cfg, consult.Request{
		Template: req.Template, Model: req.Model, Prompt: req.Prompt,
		Cwd: workspace, Caller: req.From, ParentDispatchID: req.ParentDispatchID,
		CallerEnvironments: s.callerEnvironments(cfg, req.From),
	})
	if err != nil {
		status := http.StatusBadGateway
		var validationErr *consult.ValidationError
		switch {
		case errors.As(err, &validationErr):
			status = http.StatusBadRequest
		case errors.Is(err, context.DeadlineExceeded):
			status = http.StatusGatewayTimeout
		case errors.Is(err, context.Canceled):
			status = http.StatusRequestTimeout
		}
		writeJSON(w, status, apiResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: result})
}

const (
	profileChangedMessage = "delegation profile changed during dispatch; retry"
	// staleMCPMessage is for a caller whose template names a delegation
	// profile but whose role expectation was resolved under another: its MCP
	// server predates per-template profiles and resolves roles under the
	// active profile every time, so retrying cannot succeed.
	staleMCPMessage = "this agent's leo MCP server predates per-template delegation profiles and resolves roles under the wrong profile; relaunch the agent (restart it so it starts a new leo MCP server), then dispatch again"
)

// expectTemplateConflict is the 409 message for an expect_template that does
// not match the effective profile's resolution.
func (s *Server) expectTemplateConflict(cfg *config.Config, from, parentID string) string {
	if parentID == "" && from != "" {
		if profile := cfg.TemplateDelegationProfile(s.callerTemplate(from)); profile != "" && profile != cfg.Delegation.ActiveProfile {
			return staleMCPMessage
		}
	}
	return profileChangedMessage
}

// dispatchStartStatus is the HTTP status for an error from resolving or
// starting a dispatch: a validation error is the caller's.
func dispatchStartStatus(err error) int {
	var validationErr *consult.ValidationError
	if errors.As(err, &validationErr) {
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

// effectiveProfile is the delegation profile a dispatch routes under: the
// recorded profile of its parent dispatch when nested (an unverifiable parent
// is refused), else the profile of the calling agent's template, else the
// active profile. It is the concrete profile name, or "" when delegation is
// not configured or is off.
func (s *Server) effectiveProfile(cfg *config.Config, from, parentID string) (string, error) {
	if cfg.Delegation == nil || !cfg.Delegation.IsEnabled() {
		return "", nil
	}
	recorded := ""
	if parentID != "" {
		var err error
		if recorded, err = s.consults.TreeProfile(parentID); err != nil {
			return "", err
		}
	} else {
		recorded = cfg.TemplateDelegationProfile(s.callerTemplate(from))
	}
	profile, _ := cfg.NormalizeProfile(recorded)
	return profile, nil
}

// callerRecord is the supervised agent named from. A one-shot task ("task:…")
// or an unknown name is not one.
func (s *Server) callerRecord(from string) (agent.Record, bool) {
	if from == "" || s.agentSvc == nil || strings.HasPrefix(from, "task:") {
		return agent.Record{}, false
	}
	for _, rec := range s.agentSvc.List() {
		if rec.Name == from {
			return rec, true
		}
	}
	return agent.Record{}, false
}

// callerTemplate is the template of the agent named from, "" when from names
// none.
func (s *Server) callerTemplate(from string) string {
	rec, _ := s.callerRecord(from)
	return rec.Template
}

// callerEnvironments is the effective environment list of the agent or
// one-shot task named from, which its dispatches inherit; nil when from names
// neither. A
// name that is no longer defined is passed through so the dispatch fails
// loudly instead of silently running under another account.
func (s *Server) callerEnvironments(cfg *config.Config, from string) []string {
	if from == "" {
		return nil
	}
	// A one-shot task's leo MCP server calls as "task:<name>" and runs under
	// the task's environments (see config.TaskEnv).
	if name, ok := strings.CutPrefix(from, "task:"); ok {
		if task, ok := cfg.Tasks[name]; ok {
			return cfg.EnvironmentNames(nil, task.Environments)
		}
		return nil
	}
	if rec, ok := s.callerRecord(from); ok {
		names, _, _ := agent.ResolveAgentEnvironments(cfg, rec.Name, rec.Template, rec.Environments)
		return names
	}
	return nil
}
