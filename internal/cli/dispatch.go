package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/blackpaw-studio/leo/internal/config"
	"github.com/blackpaw-studio/leo/internal/consult"
	"github.com/blackpaw-studio/leo/internal/tmux"
	"github.com/blackpaw-studio/leo/internal/web"
	"github.com/spf13/cobra"
)

func dispatchCallerPane(environ []string) string {
	pane, _ := tmux.CallerPaneFromEnv(environ)
	return pane
}

func newDispatchCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "dispatch", Short: "Run and inspect subagents"}
	cmd.AddCommand(newDispatchRunCmd(), newConsultListCmd(), newConsultWatchCmd(), newDispatchShowCmd(), newDispatchOutputCmd(), newDispatchCancelCmd(), newDispatchReleaseCmd(), newDispatchPruneCmd(), newDispatchSendCmd(), newDispatchReportCmd(), newDispatchPermissionCmd(), newDispatchPreapproveCmd(), newDispatchContextCmd(), newDispatchViewerCmd(), newDispatchAttachCmd())
	return cmd
}

func dispatchHTTP(ctx context.Context, cfg *config.Config, method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, fmt.Sprintf("http://127.0.0.1:%d%s", cfg.WebPort(), path), reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	token, err := os.ReadFile(web.APITokenPath(cfg.StatePath()))
	if err != nil {
		return fmt.Errorf("reading API token: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var envelope struct {
		OK    bool            `json:"ok"`
		Data  json.RawMessage `json:"data"`
		Error string          `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return err
	}
	if !envelope.OK {
		return fmt.Errorf("daemon: %s", envelope.Error)
	}
	return json.Unmarshal(envelope.Data, out)
}

// dispatchCallerFields names who is dispatching. A leo_dispatch child
// (LEO_DISPATCH_ID set) is identified by its parent dispatch: the daemon files
// the new run under the root caller of that parent, and the child's own
// LEO_PROCESS_NAME (dispatch:<id>) names no agent, so it is not sent as "from".
func dispatchCallerFields(getenv func(string) string) map[string]any {
	if parent := getenv("LEO_DISPATCH_ID"); consult.ValidDispatchID(parent) {
		return map[string]any{"parent_dispatch_id": parent}
	}
	if caller := getenv("LEO_PROCESS_NAME"); caller != "" {
		return map[string]any{"from": caller}
	}
	return nil
}

func newDispatchRunCmd() *cobra.Command {
	var model, effort, role, cwd, name, host, mode string
	var isolation, targetAgent string
	var environments, additionalMCP []string
	var notify, releaseOnFinish bool
	var timeout time.Duration
	cmd := &cobra.Command{Use: "run <template> <prompt> | run --role <role> <prompt>", Args: func(_ *cobra.Command, args []string) error {
		if role != "" && len(args) == 1 {
			return nil
		}
		if role == "" && len(args) == 2 {
			return nil
		}
		return fmt.Errorf("provide <template> <prompt>, or --role <role> <prompt>")
	}, RunE: func(cmd *cobra.Command, args []string) error {
		if timeout < 0 {
			return fmt.Errorf("timeout must be non-negative")
		}
		cfg, res, err := dispatch(host)
		if err != nil {
			return err
		}
		if !res.Localhost {
			return fmt.Errorf("dispatch run is not supported for remote hosts")
		}
		if targetAgent != "" && (cwd != "" || isolation != "") {
			return fmt.Errorf("--target-agent runs in the target's workspace; it cannot be combined with --cwd or --isolation")
		}
		// A --target-agent run's cwd is the target's workspace, chosen by
		// the daemon; only a plain run defaults to this directory.
		if cwd == "" && targetAgent == "" {
			cwd, err = os.Getwd()
			if err != nil {
				return err
			}
		}
		if cwd != "" {
			if cwd, err = filepath.Abs(cwd); err != nil {
				return err
			}
		}
		var started consult.Started
		if mode != "" && mode != "headless" && mode != "interactive" {
			return fmt.Errorf("mode must be headless or interactive")
		}
		template, prompt := "", ""
		if role != "" {
			prompt = args[0]
		} else {
			template, prompt = args[0], args[1]
		}
		body := map[string]any{"prompt": prompt, "model": model, "effort": effort, "name": name}
		if cwd != "" {
			body["cwd"] = cwd
		}
		if targetAgent != "" {
			body["target_agent"] = targetAgent
		}
		if mode != "" {
			body["mode"] = mode
		}
		if role != "" {
			body["role"] = role
		} else {
			body["template"] = template
		}
		for k, v := range dispatchCallerFields(os.Getenv) {
			body[k] = v
		}
		body["notify"] = notify
		if cmd.Flags().Changed("release-on-finish") {
			body["release_on_finish"] = releaseOnFinish
		}
		if isolation != "" {
			body["isolation"] = isolation
		}
		if cmd.Flags().Changed("environment") {
			body["environments"] = append([]string{}, environments...)
		}
		if len(additionalMCP) > 0 {
			body["additional_mcp_servers"] = additionalMCP
		}
		if pane := dispatchCallerPane(os.Environ()); pane != "" {
			body["caller_pane_id"] = pane
		}
		if timeout > 0 {
			body["timeout_seconds"] = timeout.Seconds()
		}
		if err := dispatchHTTP(cmd.Context(), cfg, http.MethodPost, "/api/dispatch", body, &started); err != nil {
			return err
		}
		var entries []consult.Entry
		waitID := started.ID
		// The daemon resolves an omitted mode, so wait on what it chose.
		interactive := started.Mode == consult.ModeInteractive
		if interactive {
			waitID += "#1"
		}
		if started.Note != "" {
			fmt.Fprintln(os.Stderr, started.Note)
		}
		for _, w := range started.Warnings {
			fmt.Fprintln(os.Stderr, "warning: "+w)
		}
		if err := dispatchHTTP(cmd.Context(), cfg, http.MethodGet, "/api/dispatch/wait?id="+url.QueryEscape(waitID)+"&timeout="+fmt.Sprintf("%g", timeout.Seconds()), nil, &entries); err != nil {
			return err
		}
		if len(entries) != 1 {
			return fmt.Errorf("daemon returned no dispatch result")
		}
		fmt.Fprintln(consultStdout, entries[0].Text)
		if interactive && entries[0].Outcome == consult.TurnFinished {
			return nil
		}
		if entries[0].Status != consult.StatusDone {
			return fmt.Errorf("dispatch %s: %s", entries[0].Status, entries[0].Err)
		}
		return nil
	}}
	cmd.Flags().StringVarP(&model, "model", "m", "", "model override")
	cmd.Flags().StringVar(&effort, "effort", "", "reasoning effort override")
	cmd.Flags().StringVar(&role, "role", "", "delegation role")
	cmd.Flags().StringVar(&cwd, "cwd", "", "working directory")
	cmd.Flags().StringVar(&name, "name", "", "run name")
	cmd.Flags().StringVar(&mode, "mode", "", "execution mode: interactive (default) or headless")
	cmd.Flags().DurationVar(&timeout, "timeout", 0, "optional run cap (unlimited when omitted)")
	cmd.Flags().BoolVar(&notify, "notify", true, "notify the caller when the dispatch completes")
	cmd.Flags().BoolVar(&releaseOnFinish, "release-on-finish", false, "interactive only: close the pane once a turn's result was read, keeping the run for a follow-up that reopens it (default on; --release-on-finish=false keeps the pane open)")
	cmd.Flags().StringVar(&isolation, "isolation", "", "execution isolation (worktree)")
	cmd.Flags().StringVar(&targetAgent, "target-agent", "", "run a read-only role in this local agent's workspace under a read grant from its template (share.readable_by); excludes --cwd and --isolation")
	cmd.Flags().StringSliceVar(&environments, "environment", nil, "named environments to run under, layered over the template's; replaces the inherited (caller's) list, and --environment= inherits nothing")
	cmd.Flags().StringArrayVar(&additionalMCP, "additional-mcp-server", nil, "name of an MCP server from the run account's Claude config to add to this run, on top of the template's own list (repeatable; claude with mcp: none only; a missing name is a warning)")
	addHostFlag(cmd, &host)
	return cmd
}

func newDispatchShowCmd() *cobra.Command {
	var host string
	cmd := &cobra.Command{Use: "show <id>", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		cfg, res, err := dispatch(host)
		if err != nil {
			return err
		}
		if !res.Localhost {
			return fmt.Errorf("dispatch show is not supported for remote hosts")
		}
		var record consult.Record
		if err := dispatchHTTP(cmd.Context(), cfg, http.MethodGet, "/api/dispatch/"+url.PathEscape(args[0]), nil, &record); err != nil {
			return err
		}
		return encodeDispatchShow(consultStdout, record, time.Now())
	}}
	addHostFlag(cmd, &host)
	return cmd
}

func encodeDispatchShow(out io.Writer, record consult.Record, now time.Time) error {
	return json.NewEncoder(out).Encode(struct {
		consult.Record
		ElapsedSeconds float64 `json:"elapsed_seconds"`
	}{Record: record, ElapsedSeconds: record.Elapsed(now).Seconds()})
}

func newDispatchCancelCmd() *cobra.Command {
	var host string
	cmd := &cobra.Command{Use: "cancel <id>", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		cfg, res, err := dispatch(host)
		if err != nil {
			return err
		}
		if !res.Localhost {
			return fmt.Errorf("dispatch cancel is not supported for remote hosts")
		}
		var record consult.Record
		if err := dispatchHTTP(cmd.Context(), cfg, http.MethodPost, "/api/dispatch/"+url.PathEscape(args[0])+"/cancel", nil, &record); err != nil {
			return err
		}
		fmt.Fprintln(consultStdout, record.Status)
		return nil
	}}
	addHostFlag(cmd, &host)
	return cmd
}

func newDispatchReleaseCmd() *cobra.Command {
	var host string
	cmd := &cobra.Command{Use: "release <id>", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		cfg, res, err := dispatch(host)
		if err != nil {
			return err
		}
		if !res.Localhost {
			return fmt.Errorf("dispatch release is not supported for remote hosts")
		}
		var record consult.Record
		if err := dispatchHTTP(cmd.Context(), cfg, http.MethodPost, "/api/dispatch/"+url.PathEscape(args[0])+"/release", nil, &record); err != nil {
			return err
		}
		fmt.Fprintln(consultStdout, record.Status)
		return nil
	}}
	addHostFlag(cmd, &host)
	return cmd
}

func newDispatchSendCmd() *cobra.Command {
	var host string
	cmd := &cobra.Command{Use: "send <id> <message>", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		cfg, res, err := dispatch(host)
		if err != nil {
			return err
		}
		if !res.Localhost {
			return fmt.Errorf("dispatch send is not supported for remote hosts")
		}
		var result consult.SendResult
		if err := dispatchHTTP(cmd.Context(), cfg, http.MethodPost, "/api/dispatch/"+url.PathEscape(args[0])+"/send", map[string]string{"message": args[1]}, &result); err != nil {
			return err
		}
		fmt.Fprintf(consultStdout, "%s %t\n", result.TurnID, result.Delivered)
		return nil
	}}
	addHostFlag(cmd, &host)
	return cmd
}

// dispatch report is intentionally a no-op outside leo-launched harnesses:
// Codex/Claude invoke every configured hook for ordinary sessions too. The
// command string is fixed (codex hook trust is hash-based), so routing is by
// environment: a dispatch run wins; otherwise a supervised agent launched
// with attention hooks reports its turn state.
func newDispatchReportCmd() *cobra.Command {
	return &cobra.Command{Use: "report", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if id, configPath := os.Getenv("LEO_DISPATCH_ID"), os.Getenv("LEO_CONFIG"); id != "" {
			if configPath == "" {
				return nil
			}
			return reportDispatch(cmd.InOrStdin(), id, configPath)
		}
		if token, port := os.Getenv("LEO_ATTENTION_TOKEN"), os.Getenv("LEO_WEB_PORT"); token != "" && port != "" {
			// Best-effort: a daemon that is down must not surface as a hook
			// failure inside the agent's own UI.
			if err := reportAttention(cmd.InOrStdin(), token, port); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "leo: attention report: %v\n", err)
			}
		}
		return nil
	}}
}

// attentionReportTimeout bounds an attention hook so a dead daemon delays
// the agent's turn boundary by at most this long.
const attentionReportTimeout = 5 * time.Second

// reportAttention relays a supervised agent's hook payload with its
// per-launch attention token; the daemon resolves the token to the agent.
func reportAttention(stdin io.Reader, token, port string) error {
	if _, err := strconv.Atoi(port); err != nil {
		return fmt.Errorf("invalid LEO_WEB_PORT %q", port)
	}
	deadline := time.Now().Add(attentionReportTimeout)
	payload, err := readHookPayload(stdin, deadline)
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]any{"token": token, "payload": json.RawMessage(payload)})
	if err != nil {
		return err
	}
	path := fmt.Sprintf("http://127.0.0.1:%s/api/agent/hook", port)
	if consult.IsToolActivityReport(payload) {
		// Tool hooks run on every tool call: one quick attempt, so a dead
		// daemon cannot stall each call by the full turn-event budget.
		return postReport(path, os.Getenv("LEO_API_TOKEN"), body, time.Now().Add(toolReportTimeout), 1)
	}
	return postReport(path, os.Getenv("LEO_API_TOKEN"), body, deadline, reportAttempts)
}

func reportDispatch(stdin io.Reader, id, configPath string) error {
	deadline := time.Now().Add(20 * time.Second)
	payload, err := readHookPayload(stdin, deadline)
	if err != nil {
		return err
	}
	if consult.IsToolActivityReport(payload) {
		// Tool hooks run on every tool call and only keep the run from
		// reading stalled, so a lost one costs nothing: one quick attempt,
		// never a hook error in the agent's own UI.
		_ = postDispatchReport(id, configPath, payload, time.Now().Add(toolReportTimeout), 1)
		return nil
	}
	return postDispatchReport(id, configPath, payload, deadline, reportAttempts)
}

func postDispatchReport(id, configPath string, payload []byte, deadline time.Time, attempts int) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return err
	}
	eventID := fmt.Sprintf("%x", buf)
	body, err := json.Marshal(map[string]any{"event_id": eventID, "payload": json.RawMessage(payload)})
	if err != nil {
		return err
	}
	path := fmt.Sprintf("http://127.0.0.1:%d/api/dispatch/%s/report", cfg.WebPort(), url.PathEscape(id))
	return postReport(path, os.Getenv("LEO_API_TOKEN"), body, deadline, attempts)
}

// readHookPayload reads the hook's JSON stdin, bounded in size and time.
func readHookPayload(stdin io.Reader, deadline time.Time) ([]byte, error) {
	type readResult struct {
		data []byte
		err  error
	}
	read := make(chan readResult, 1)
	go func() { data, err := io.ReadAll(io.LimitReader(stdin, 1<<20)); read <- readResult{data, err} }()
	select {
	case result := <-read:
		if result.err != nil {
			return nil, result.err
		}
		if !json.Valid(result.data) {
			return nil, fmt.Errorf("invalid hook payload")
		}
		return result.data, nil
	case <-time.After(time.Until(deadline)):
		return nil, context.DeadlineExceeded
	}
}

// reportAttempts is how often a turn or session report is tried before the
// hook gives up.
const reportAttempts = 3

// toolReportTimeout bounds a tool-event hook, which runs synchronously on
// every tool call.
var toolReportTimeout = 1500 * time.Millisecond

// postReport POSTs body with up to attempts tries before deadline.
func postReport(path, token string, body []byte, deadline time.Time, attempts int) error {
	var last error
	for attempt := 0; attempt < attempts && time.Now().Before(deadline); attempt++ {
		ctx, cancel := context.WithDeadline(context.Background(), minTime(deadline, time.Now().Add(3*time.Second)))
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(body))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			resp, callErr := (&http.Client{}).Do(req)
			if callErr == nil {
				resp.Body.Close()
				if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					cancel()
					return nil
				}
				last = fmt.Errorf("report returned status %d", resp.StatusCode)
			} else {
				last = callErr
			}
		} else {
			last = err
		}
		cancel()
		if attempt < attempts-1 {
			select {
			case <-time.After(time.Duration(attempt+1) * 200 * time.Millisecond):
			case <-time.After(time.Until(deadline)):
			}
		}
	}
	if last == nil {
		last = context.DeadlineExceeded
	}
	return last
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
