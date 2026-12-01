package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/blackpaw-studio/leo/internal/agent"
	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/web/schema"
)

// resolveAgentQuery resolves a shorthand query to the canonical agent name
// using the configured AgentService. Resolve itself matches dormant agents
// exactly like live ones, so no separate fallback is needed here. Returns a
// classified HTTP status so callers can respond consistently (404 not found,
// 409 ambiguous, 500 other).
func resolveAgentQuery(svc interface {
	Resolve(query string) (agent.Record, error)
}, query string) (agent.Record, int, error) {
	rec, err := svc.Resolve(query)
	if err == nil {
		return rec, http.StatusOK, nil
	}
	var nf *agent.ErrNotFound
	var amb *agent.ErrAmbiguous
	switch {
	case errors.As(err, &nf):
		return agent.Record{}, http.StatusNotFound, err
	case errors.As(err, &amb):
		return agent.Record{}, http.StatusConflict, err
	default:
		return agent.Record{}, http.StatusInternalServerError, err
	}
}

// apiResponse is the standard JSON envelope for API endpoints.
type apiResponse struct {
	OK    bool   `json:"ok"`
	Data  any    `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
	// Code is a stable machine-readable error class, set only where an
	// endpoint documents one (see ClassifyEnvironmentError).
	Code string `json:"code,omitempty"`
	// Errors lists per-field problems of a 422 from the config API; field ""
	// is form-level.
	Errors []schema.Problem `json:"errors,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, resp apiResponse) {
	_ = encodeJSON(w, status, resp)
}

// encodeJSON is writeJSON reporting whether the response was written.
func encodeJSON(w http.ResponseWriter, status int, resp apiResponse) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(resp)
}

// handleAPIAgentSpawn spawns an ephemeral agent from a template.
// POST /api/agent/spawn  {template: "coding", repo: "owner/repo" or "name"}
func (s *Server) handleAPIAgentSpawn(w http.ResponseWriter, r *http.Request) {
	if s.agentSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, apiResponse{Error: "agent service not available"})
		return
	}

	var req struct {
		Template string `json:"template"`
		Repo     string `json:"repo"`
		// Workspace is an absolute local directory to run in (no template
		// workspace is created); incompatible with repo.
		Workspace string            `json:"workspace,omitempty"`
		Name      string            `json:"name,omitempty"`
		Branch    string            `json:"branch,omitempty"`
		Base      string            `json:"base,omitempty"`
		Prompt    string            `json:"prompt,omitempty"`
		Env       map[string]string `json:"env,omitempty"`
		// Environments overrides the template's named environments for this
		// agent only.
		Environments []string `json:"environments,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: fmt.Sprintf("invalid request: %v", err)})
		return
	}

	// Choosing the directory an agent runs in is an operator decision, the
	// same line the config API draws for template workspaces: an agent token
	// (which also passes /api/* auth) must not point a spawn at, say, ~/.ssh.
	if req.Workspace != "" && !s.isOperatorBearer(extractBearer(r.Header.Get("Authorization"))) {
		writeJSON(w, http.StatusForbidden, apiResponse{Error: "workspace requires the operator token", Code: codeWorkspaceRequiresOperator})
		return
	}

	rec, err := s.agentSvc.Spawn(r.Context(), agent.SpawnSpec{
		Template: req.Template,
		Repo:     req.Repo,
		Name:     req.Name,
		Branch:   req.Branch,
		Base:     req.Base,
		Prompt:   req.Prompt,
		Env:      req.Env,

		Workspace:    req.Workspace,
		Environments: req.Environments,
	})
	if err != nil {
		writeEnvironmentError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: map[string]string{
		"name":      rec.Name,
		"workspace": rec.Workspace,
	}})
}

// handleAPIAgentStop stops a running ephemeral agent, making it dormant.
// POST /api/agent/stop  {name: "agent-coding-leo", wake_on_message: false}
//
// wake_on_message carries intent, not state: true lets a subsequent inbound
// message auto-start the agent again (mirroring the idle sweep's own stop);
// false (the default, and what every user-facing surface passes) leaves it
// dormant until an operator calls /api/agent/start explicitly.
func (s *Server) handleAPIAgentStop(w http.ResponseWriter, r *http.Request) {
	if s.agentSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, apiResponse{Error: "agent service not available"})
		return
	}

	var req struct {
		Name          string `json:"name"`
		WakeOnMessage bool   `json:"wake_on_message,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: fmt.Sprintf("invalid request: %v", err)})
		return
	}

	if req.Name == "" {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: "name is required"})
		return
	}

	rec, status, err := resolveAgentQuery(s.agentSvc, req.Name)
	if err != nil {
		writeJSON(w, status, apiResponse{Error: err.Error()})
		return
	}
	if err := s.agentSvc.Stop(rec.Name, agent.StopOptions{WakeOnMessage: req.WakeOnMessage}); err != nil {
		writeJSON(w, http.StatusInternalServerError, apiResponse{Error: err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, apiResponse{OK: true})
}

// handleAPIAgentStart starts a dormant agent via JSON, rejoining its prior
// session.
// POST /api/agent/start  {name: "agent-name"}
//
// Unlike stop this does NOT resolve shorthand: Manager.Resolve matches live
// agents only, and a dormant agent is not live. Callers pass the exact agent
// name; Start looks it up in the agentstore itself.
func (s *Server) handleAPIAgentStart(w http.ResponseWriter, r *http.Request) {
	if s.agentSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, apiResponse{Error: "agent service not available"})
		return
	}

	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: fmt.Sprintf("invalid request: %v", err)})
		return
	}
	if req.Name == "" {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: "name is required"})
		return
	}

	if err := s.agentSvc.Start(req.Name); err != nil {
		writeJSON(w, http.StatusInternalServerError, apiResponse{Error: err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: map[string]string{
		"name":   req.Name,
		"status": "starting",
	}})
}

// handleAPIAgentList returns all running ephemeral agents.
// GET /api/agent/list
func (s *Server) handleAPIAgentList(w http.ResponseWriter, r *http.Request) {
	if s.agentSvc == nil {
		writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: []agent.Record{}})
		return
	}
	writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: s.agentSvc.List()})
}

// templateInfo is the trimmed public view of a template — enough to pick one
// to spawn from, and nothing more.
//
// It deliberately carries EnvKeys rather than the env map: /api/template/list
// is what the leo_list_templates MCP tool serves, so every value in this
// payload lands in the calling agent's context (and its transcript, and any
// summary it writes). Template env routinely holds live credentials. Key names
// answer "what does this template configure?" without disclosing any of them.
type templateInfo struct {
	Name      string   `json:"name"`
	Workspace string   `json:"workspace,omitempty"`
	Model     string   `json:"model,omitempty"`
	Harness   string   `json:"harness,omitempty"`
	MaxTurns  int      `json:"max_turns,omitempty"`
	Channels  []string `json:"channels,omitempty"`
	AddDirs   []string `json:"add_dirs,omitempty"`
	EnvKeys   []string `json:"env_keys,omitempty"`
	// Environments are the template's named environments (names only).
	Environments []string `json:"environments,omitempty"`
}

// handleAPITemplateList returns all configured templates.
// GET /api/template/list
func (s *Server) handleAPITemplateList(w http.ResponseWriter, r *http.Request) {
	cfg, ok := s.loadConfigForAPI(w)
	if !ok {
		return
	}

	templates := make([]templateInfo, 0, len(cfg.Templates))
	for name, tmpl := range cfg.Templates {
		templates = append(templates, templateInfo{
			Name:      name,
			Workspace: tmpl.Workspace,
			Model:     tmpl.Model,
			Harness:   tmpl.Harness,
			MaxTurns:  tmpl.MaxTurns,
			Channels:  tmpl.Channels,
			AddDirs:   tmpl.AddDirs,
			EnvKeys:   tmpl.Env.Keys(),

			Environments: tmpl.Environments,
		})
	}
	// Config maps iterate in random order; sort so the listing is stable
	// across calls (and so tests can index it).
	sort.Slice(templates, func(i, j int) bool { return templates[i].Name < templates[j].Name })

	writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: templates})
}

// handlePartialAgents renders the agents.html fragment. It's no longer a
// standalone route (the /agents page renders it via handlePage), but
// handleWebAgentRename still calls it directly to re-render the list in
// place after a rename.
func (s *Server) handlePartialAgents(w http.ResponseWriter, r *http.Request) {
	data, err := s.buildAgentsData(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	s.templates.ExecuteTemplate(w, "agents.html", data) //nolint:errcheck
}

type agentData struct {
	Name      string
	Status    string
	StartedAt time.Time
	Restarts  int
	Branch    string
	Bridge    string // agent.Record.BridgeSummary
	// Environments is the agent's own override, comma-joined for the inline
	// edit form; empty means the template's list applies.
	Environments string
	// MovedTo is the host a stopped agent was moved to: the row shows a
	// badge and no live Start button.
	MovedTo string
}

// handleWebAgentSpawn spawns an agent via the web UI (form post).
func (s *Server) handleWebAgentSpawn(w http.ResponseWriter, r *http.Request) {
	if s.agentSvc == nil {
		s.renderFlash(w, "error", "Agent service not available")
		return
	}

	if err := r.ParseForm(); err != nil {
		s.renderFlash(w, "error", fmt.Sprintf("Invalid form: %v", err))
		return
	}

	templateName := r.FormValue("template")
	repo := r.FormValue("repo")
	if templateName == "" {
		s.renderFlash(w, "error", "Template is required")
		return
	}

	rec, err := s.agentSvc.Spawn(r.Context(), agent.SpawnSpec{
		Template:     templateName,
		Repo:         repo,
		Environments: parseEnvironmentsCSV(r.FormValue("environments")),
	})
	if err != nil {
		s.renderFlash(w, "error", err.Error())
		return
	}

	s.renderFlash(w, "success", fmt.Sprintf("Agent %q spawned — connect via Claude web or app", agent.DisplayName(rec.Name)))
}

// handleWebAgentStop stops an agent via the web UI (form post), making it
// dormant with WakeOnMessage=false (an operator-initiated stop is never
// auto-wakeable), then re-renders the agents partial so the card flips from
// its Stop button to Start/Delete. No confirmation is required — stop is
// reversible via Start, unlike Delete. Resolve matches dormant agents
// (including a failed-restore record kept Stopped by RestoreAgents) exactly
// like live ones, so it can still be acted on from the web UI rather than
// being a permanently stuck entry.
func (s *Server) handleWebAgentStop(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if s.agentSvc == nil {
		s.renderFlashToContainer(w, "error", "Agent service not available")
		return
	}

	rec, _, err := resolveAgentQuery(s.agentSvc, name)
	if err != nil {
		s.renderFlashToContainer(w, "error", fmt.Sprintf("Failed to find agent: %v", err))
		return
	}
	if err := s.agentSvc.Stop(rec.Name, agent.StopOptions{}); err != nil {
		s.renderFlashToContainer(w, "error", fmt.Sprintf("Failed to stop agent: %v", err))
		return
	}

	s.handlePartialAgents(w, r)
}

// handleWebAgentStart starts a dormant agent via the web UI (form post),
// rejoining its prior session, then re-renders the agents partial so the
// status flips back to running. Takes the canonical name straight from the
// path — the agents template only ever posts {{.Name}}, and unlike stop/
// rename we cannot round-trip through resolveAgentQuery here (Manager.Resolve
// matches live agents only, and a dormant agent is not live). Start looks up
// the agentstore itself.
//
// On success the button's hx-target (#agents-content, outerHTML swap)
// receives the re-rendered list; the error path retargets to
// #flash-container, mirroring handleWebAgentRename's swap strategy.
func (s *Server) handleWebAgentStart(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if s.agentSvc == nil {
		s.renderFlashToContainer(w, "error", "Agent service not available")
		return
	}
	if err := s.agentSvc.Start(name); err != nil {
		s.renderFlashToContainer(w, "error", fmt.Sprintf("Failed to start agent: %v", err))
		return
	}
	s.handlePartialAgents(w, r)
}

// handleWebAgentDelete permanently removes an agent's record — plus its
// worktree and branch when it has one — via the web UI (htmx hx-delete).
// Refuses a live agent with the same "stop it first" message the CLI and
// picker give; the button's hx-confirm (see deleteConfirmText) already told
// the operator what would be removed before this request ever fired.
func (s *Server) handleWebAgentDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if s.agentSvc == nil {
		s.renderFlashToContainer(w, "error", "Agent service not available")
		return
	}
	if err := s.agentSvc.Delete(r.Context(), name, agent.DeleteOptions{DeleteBranch: true}); err != nil {
		s.renderFlashToContainer(w, "error", fmt.Sprintf("Failed to delete agent: %v", err))
		return
	}
	s.handlePartialAgents(w, r)
}

// renameErrorStatus classifies a Manager.Rename error into an HTTP status,
// mirroring how the daemon maps the same sentinels: collisions/unchanged/invalid
// names are client errors (4xx), everything else is a server error.
func renameErrorStatus(err error) int {
	switch {
	case errors.Is(err, agent.ErrAgentNameTaken):
		return http.StatusConflict
	case errors.Is(err, agent.ErrAgentNameUnchanged), errors.Is(err, agent.ErrInvalidAgentName):
		return http.StatusBadRequest
	default:
		// Resolve failures (not found / ambiguous) surface here too; treat an
		// unresolvable agent as a bad request from the caller's perspective.
		return http.StatusBadRequest
	}
}

// handleAPIAgentRename renames an agent via JSON.
// POST /api/agent/{name}/rename  {new_name: "renamed-agent"}
func (s *Server) handleAPIAgentRename(w http.ResponseWriter, r *http.Request) {
	if s.agentSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, apiResponse{Error: "agent service not available"})
		return
	}

	name := r.PathValue("name")

	var req struct {
		NewName string `json:"new_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: fmt.Sprintf("invalid request: %v", err)})
		return
	}
	if req.NewName == "" {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: "new_name is required"})
		return
	}

	updated, err := s.agentSvc.Rename(name, req.NewName)
	if err != nil {
		writeJSON(w, renameErrorStatus(err), apiResponse{Error: err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: map[string]string{
		"name":      updated.Name,
		"workspace": updated.Workspace,
	}})
}

// handleWebAgentRename renames an agent via the web UI (form post), then
// re-renders the agents partial so the new name shows immediately.
//
// The rename form targets #agents-content with an outerHTML swap so the SUCCESS
// path can re-render the list in place. On the ERROR path that target is wrong:
// outerHTML-swapping a flash fragment into #agents-content would destroy the
// agents tab (spawn form + list) and remove the swap target itself. To stay
// consistent with every other flash-emitting action in this UI, the error path
// retargets the response to the shared #flash-container (innerHTML) via htmx
// response headers, then renders the flash exactly like stop/spawn do. Stock
// htmx only swaps 2xx responses and there is no global error-swap hook, so the
// flash is returned with a 200 status (the message conveys the failure).
func (s *Server) handleWebAgentRename(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if s.agentSvc == nil {
		s.renderFlashToContainer(w, "error", "Agent service not available")
		return
	}

	newName := r.FormValue("new_name")
	if newName == "" {
		s.renderFlashToContainer(w, "error", "New name is required")
		return
	}

	if _, err := s.agentSvc.Rename(name, newName); err != nil {
		s.renderFlashToContainer(w, "error", fmt.Sprintf("Failed to rename agent: %v", err))
		return
	}

	// Re-render the agents partial so the renamed agent appears in place.
	s.handlePartialAgents(w, r)
}

// renderFlashToContainer renders a flash for an action whose form targets a
// non-#flash-container element, redirecting the swap to the shared flash
// container so the tab/list it would otherwise replace stays intact. It mirrors
// the rest of the UI's convention (#flash-container / innerHTML, 200 status).
func (s *Server) renderFlashToContainer(w http.ResponseWriter, typ, msg string) {
	w.Header().Set("HX-Retarget", "#flash-container")
	w.Header().Set("HX-Reswap", "innerHTML")
	s.renderFlash(w, typ, msg)
}

// --- Task API endpoints (JSON, used by channel plugins and external clients) ---

// taskInfo is the JSON representation of a task for the API.
type taskInfo struct {
	Name     string `json:"name"`
	Schedule string `json:"schedule"`
	Enabled  bool   `json:"enabled"`
	NextRun  string `json:"next_run,omitempty"`
	LastExit *int   `json:"last_exit,omitempty"`
}

// handleAPITaskList returns all tasks with their status.
// GET /api/task/list
func (s *Server) handleAPITaskList(w http.ResponseWriter, r *http.Request) {
	cfg, ok := s.loadConfigForAPI(w)
	if !ok {
		return
	}

	cronMap := make(map[string]string)
	if s.scheduler != nil {
		for _, e := range s.scheduler.List() {
			cronMap[e.Name] = e.Next.Format(time.RFC3339)
		}
	}

	var tasks []taskInfo
	for name, task := range cfg.Tasks {
		ti := taskInfo{
			Name:     name,
			Schedule: task.Schedule,
			Enabled:  task.Enabled,
		}
		if next, ok := cronMap[name]; ok {
			ti.NextRun = next
		}
		tasks = append(tasks, ti)
	}

	writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: tasks})
}

// handleAPITaskRun triggers a task via the API.
// POST /api/task/{name}/run
func (s *Server) handleAPITaskRun(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")

	cfg, ok := s.loadConfigForAPI(w)
	if !ok {
		return
	}
	if _, ok := cfg.Tasks[name]; !ok {
		writeJSON(w, http.StatusNotFound, apiResponse{Error: fmt.Sprintf("task %q not found", name)})
		return
	}

	if err := s.launchTask(name); err != nil {
		writeJSON(w, http.StatusInternalServerError, apiResponse{Error: fmt.Sprintf("starting task: %v", err)})
		return
	}

	writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: map[string]string{"name": name, "status": "started"}})
}

// handleAPITaskToggle toggles a task's enabled state via the API.
// POST /api/task/{name}/toggle
func (s *Server) handleAPITaskToggle(w http.ResponseWriter, r *http.Request) {
	defer s.lockConfigWrite()()
	name := r.PathValue("name")

	cfg, ok := s.loadConfigForAPI(w)
	if !ok {
		return
	}
	task, ok := cfg.Tasks[name]
	if !ok {
		writeJSON(w, http.StatusNotFound, apiResponse{Error: fmt.Sprintf("task %q not found", name)})
		return
	}

	task.Enabled = !task.Enabled
	cfg.Tasks[name] = task

	if errMsg := s.validateAndSave(cfg); errMsg != "" {
		writeJSON(w, http.StatusInternalServerError, apiResponse{Error: errMsg})
		return
	}
	if warn := s.reloadConfigOrWarn(); warn != "" {
		writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: map[string]string{"name": name, "warning": warn}})
		return
	}

	action := "enabled"
	if !task.Enabled {
		action = "disabled"
	}
	writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: map[string]string{"name": name, "status": action}})
}

// parseEnvironmentsCSV splits a comma-separated environment list from a form
// field, trimming blanks. An empty field yields nil ("no override").
func parseEnvironmentsCSV(raw string) []string {
	var names []string
	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimSpace(part); part != "" {
			names = append(names, part)
		}
	}
	return names
}

// Error codes of the environment endpoints.
const (
	codeUnknownEnvironment  = "unknown_environment"
	codePersistentTask      = "persistent_task"
	codeHarnessMismatch     = "harness_mismatch"
	codeClaudeNotFound      = "claude_not_found"
	CodeConfigUnavailable   = "config_unavailable"
	codeUnknownTemplate     = "unknown_template"
	codeInvalidEnvironments = "invalid_environments"
	codeInvalidName         = "invalid_name"

	// codeWorkspaceRequiresOperator: a spawn named a workspace without the
	// operator token.
	codeWorkspaceRequiresOperator = "workspace_requires_operator"
	// codeInvalidLeadEntry: the template or environment comes from a follow
	// lead and is unusable on this host; the message carries the reason.
	codeInvalidLeadEntry = "invalid_lead_entry"
)

// ClassifyEnvironmentError picks the HTTP status and stable error code for a
// spawn / set-environment failure from its typed error. Anything else is an
// unclassified 500 with no code. The daemon's socket routes reuse it so both
// transports report the same codes.
func ClassifyEnvironmentError(err error) (int, string) {
	var (
		unknown     *config.UnknownEnvironmentError
		invalidEnvs *config.InvalidEnvironmentsError
		unknownTmpl *agent.UnknownTemplateError
		bound       *agent.PersistentTaskError
		mismatch    *agent.HarnessMismatchError
		invalidLead *config.InvalidEntryError
		badWS       *agent.WorkspaceError
	)
	switch {
	case errors.As(err, &badWS):
		return http.StatusBadRequest, badWS.Code
	case errors.As(err, &invalidLead):
		return http.StatusBadRequest, codeInvalidLeadEntry
	case errors.As(err, &unknown):
		return http.StatusBadRequest, codeUnknownEnvironment
	case errors.As(err, &invalidEnvs):
		return http.StatusBadRequest, codeInvalidEnvironments
	case errors.As(err, &unknownTmpl):
		return http.StatusBadRequest, codeUnknownTemplate
	case errors.Is(err, agent.ErrInvalidAgentName):
		return http.StatusBadRequest, codeInvalidName
	case errors.As(err, &bound):
		return http.StatusConflict, codePersistentTask
	case errors.As(err, &mismatch):
		return http.StatusConflict, codeHarnessMismatch
	case errors.Is(err, agent.ErrClaudeNotFound):
		return http.StatusFailedDependency, codeClaudeNotFound
	}
	return http.StatusInternalServerError, ""
}

// writeEnvironmentError renders a spawn / set-environment failure.
func writeEnvironmentError(w http.ResponseWriter, err error) {
	status, code := ClassifyEnvironmentError(err)
	writeJSON(w, status, apiResponse{Error: err.Error(), Code: code})
}

// handleAPIAgentSetEnvironments re-points an agent at a different ordered list
// of named environments, restarting it with its conversation resumed. An empty
// list clears the override so the template's environments apply.
// POST /api/agent/{name}/environments  {environments: ["work"]}
func (s *Server) handleAPIAgentSetEnvironments(w http.ResponseWriter, r *http.Request) {
	if s.agentSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, apiResponse{Error: "agent service not available"})
		return
	}
	var req struct {
		Environments []string `json:"environments"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, apiResponse{Error: fmt.Sprintf("invalid request: %v", err)})
		return
	}
	rec, status, err := resolveAgentQuery(s.agentSvc, r.PathValue("name"))
	if err != nil {
		writeJSON(w, status, apiResponse{Error: err.Error()})
		return
	}
	res, err := s.agentSvc.SetEnvironments(rec.Name, req.Environments)
	if err != nil {
		writeEnvironmentError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, apiResponse{OK: true, Data: res})
}

// handleWebAgentSetEnvironments is the agents-list form for
// handleAPIAgentSetEnvironments: success re-renders the list in place, failure
// flashes to the shared container (same convention as rename).
func (s *Server) handleWebAgentSetEnvironments(w http.ResponseWriter, r *http.Request) {
	if s.agentSvc == nil {
		s.renderFlashToContainer(w, "error", "Agent service not available")
		return
	}
	rec, _, err := resolveAgentQuery(s.agentSvc, r.PathValue("name"))
	if err != nil {
		s.renderFlashToContainer(w, "error", err.Error())
		return
	}
	if _, err := s.agentSvc.SetEnvironments(rec.Name, parseEnvironmentsCSV(r.FormValue("environments"))); err != nil {
		s.renderFlashToContainer(w, "error", fmt.Sprintf("Failed to set environments: %v", err))
		return
	}
	s.handlePartialAgents(w, r)
}
