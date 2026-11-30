package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/blackpaw-studio/leo/internal/harness/antigravity"
)

// newHookCmd groups the hook entry points harnesses call back into. Hidden:
// harness plugins invoke it, never users.
func newHookCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "hook", Hidden: true, Short: "Harness hook entry points (called by harness plugins)"}
	cmd.AddCommand(newAntigravityHookCmd())
	return cmd
}

// agyReportTimeout bounds one hook's daemon report. agy hooks run
// synchronously in its agent loop.
var agyReportTimeout = 20 * time.Second

// newAntigravityHookCmd is the hook the leo agy plugin installs for every
// event. The plugin is global, so it also runs inside the user's own agy
// sessions: without leo's session env it prints the pass-through reply and
// does nothing else. Stdout is always one JSON object and the exit code is
// always 0, whatever fails: a failing hook must never break the agent.
func newAntigravityHookCmd() *cobra.Command {
	return &cobra.Command{
		Use:          "antigravity <event>",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			reply := runAntigravityHook(cmd.InOrStdin(), cmd.ErrOrStderr(), args[0], os.Getenv)
			_, err := fmt.Fprintln(cmd.OutOrStdout(), string(reply))
			return err
		},
	}
}

func runAntigravityHook(stdin io.Reader, stderr io.Writer, event string, getenv func(string) string) []byte {
	reply := antigravity.PassThroughReply(event)
	dispatchID, process := getenv("LEO_DISPATCH_ID"), getenv("LEO_PROCESS_NAME")
	if dispatchID == "" && process == "" {
		_, _ = io.Copy(io.Discard, io.LimitReader(stdin, 1<<20))
		return reply
	}
	payload, err := readHookPayload(stdin, time.Now().Add(attentionReportTimeout))
	if err != nil {
		fmt.Fprintf(stderr, "leo: agy %s hook: %v\n", event, err)
	}
	if event == "PreToolUse" {
		return antigravity.PreToolUseReply(payload, antigravity.ToolPolicy{
			ReadOnly:    getenv(antigravity.EnvReadOnly) == "1",
			NoSubagents: dispatchID != "",
			StripTmux:   getenv("TMUX") != "",
		})
	}
	if event == "SessionStart" {
		// The context does not depend on the payload: inject it even when
		// the payload could not be read.
		reply = antigravity.SessionStartReply(getenv(antigravity.EnvSystemContext))
	}
	if err != nil {
		return reply
	}
	if event == "SessionStart" && process != "" {
		recordAgyConversation(stderr, payload, process, getenv("HOME"))
	}
	if configPath := getenv("LEO_CONFIG"); dispatchID != "" && configPath != "" {
		reportAgyDispatch(stderr, payload, dispatchID, configPath)
	}
	return reply
}

// recordAgyConversation stores the conversation id for the driver's
// session-id discovery (agy cannot take a pinned id at launch).
func recordAgyConversation(stderr io.Writer, payload []byte, process, home string) {
	in, err := antigravity.ParseHookInput(payload)
	if err == nil {
		err = antigravity.RecordConversation(map[string]string{"HOME": home}, process, in.ConversationID)
	}
	if err != nil {
		fmt.Fprintf(stderr, "leo: agy SessionStart hook: %v\n", err)
	}
}

// reportAgyDispatch relays one agy hook to the daemon's dispatch report route
// in the Claude-shaped form the daemon reads. Failures are logged only.
func reportAgyDispatch(stderr io.Writer, payload []byte, dispatchID, configPath string) {
	report, ok, err := antigravity.Translate(payload)
	if err != nil {
		fmt.Fprintf(stderr, "leo: agy hook: %v\n", err)
		return
	}
	if !ok {
		return
	}
	body, err := json.Marshal(report)
	if err != nil {
		fmt.Fprintf(stderr, "leo: agy hook: %v\n", err)
		return
	}
	if err := postDispatchReport(dispatchID, configPath, body, time.Now().Add(agyReportTimeout), reportAttempts); err != nil {
		fmt.Fprintf(stderr, "leo: agy dispatch report: %v\n", err)
	}
}
