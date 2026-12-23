package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/blackpaw-studio/leo/internal/agent"
	"github.com/blackpaw-studio/leo/internal/daemon"
	"github.com/blackpaw-studio/leo/internal/prompt"
)

// maybeRestartStaleAgents runs after a successful daemon restart: it asks the
// (new) daemon which running agents would change if restarted, and offers to
// bounce exactly those.
//
// Ordering is load-bearing. The re-resolution happens inside the daemon, so
// asking one that is still running the previous binary would answer with the
// old binary's logic — hence this is only ever called once the daemon has been
// restarted. A failure to reach the daemon is reported and swallowed: the
// update itself succeeded, and a broken drift check must not fail it.
func maybeRestartStaleAgents(ctx context.Context, homePath string, in *bufio.Reader) {
	stale, err := daemon.AgentStale(ctx, homePath)
	if err != nil {
		// Always surfaced, deliberately. The daemon was just restarted onto
		// this binary, so it serves /agents/stale by definition — an error
		// here means the check genuinely failed (daemon didn't come back,
		// socket unreachable), and silently skipping it would leave the
		// operator believing their agents were checked when they weren't.
		warn.Printf("Could not check agents for pending changes: %v\n", err)
		return
	}
	// Total live count is context only ("3 of 9"), so a failure to fetch
	// it degrades the header rather than the feature.
	running := 0
	if recs, err := daemon.AgentList(ctx, homePath); err == nil {
		running = countLiveAgents(recs)
	}

	if err := promptStaleAgentRestart(stale, running, os.Stdout, in, prompt.IsInteractive(), flushStdinTTY, func(name string) error {
		_, err := daemon.AgentRestart(ctx, homePath, name)
		return err
	}); err != nil {
		warn.Printf("Restarting agents: %v\n", err)
	}
}

// countLiveAgents counts the agents the supervisor holds — the same set
// StaleAgents checks — so the "N of M" header stays consistent. Right after a
// daemon restart many are still "starting", so counting only "running" would
// undercount; only dormant (stopped) records are left out.
func countLiveAgents(recs []agent.Record) int {
	n := 0
	for _, r := range recs {
		if r.Status != "stopped" {
			n++
		}
	}
	return n
}

// promptStaleAgentRestart renders the drift report and, when the operator
// agrees, restarts exactly the listed agents via restart.
//
// Prints nothing at all when there is no drift — the common case after most
// updates. Without a terminal it lists the agents and names the remedy but
// bounces nothing: restarting an agent interrupts whatever turn it is running,
// which is not something to do unattended on an empty stdin read.
//
// A per-agent failure is reported and the batch continues, matching
// RestartAll's semantics. The returned error is reserved for a failure of the
// prompt itself; a failed restart never fails the update.
func promptStaleAgentRestart(stale []agent.StaleAgent, totalRunning int, out io.Writer, reader *bufio.Reader, interactive bool, flushTTY func() error, restart func(name string) error) error {
	if len(stale) == 0 {
		return nil
	}

	fmt.Fprintf(out, "\n%s would pick up changes:\n", staleHeadcount(len(stale), totalRunning))
	for _, s := range stale {
		fmt.Fprintf(out, "  %-24s %s\n", s.Name, describeDrift(s))
	}

	if !interactive {
		fmt.Fprintf(out, "\nRestart them when ready with: leo agent restart --all\n")
		return nil
	}
	discardPendingInput(reader, flushTTY)
	// An unreadable answer (EOF, closed terminal) is a skip, not a yes.
	if ok, err := prompt.ReadYesNo(reader, "\nRestart them now?", true); err != nil || !ok {
		fmt.Fprintf(out, "Skipped. Restart them later with: leo agent restart --all\n")
		return nil
	}

	for _, s := range stale {
		if err := restart(s.Name); err != nil {
			fmt.Fprintf(out, "  %-24s failed: %v\n", s.Name, err)
			continue
		}
		fmt.Fprintf(out, "  %-24s restarted\n", s.Name)
	}
	return nil
}

// staleHeadcount renders "3 of 9 running agents", degrading to a bare count
// when the running total could not be fetched or would read oddly.
func staleHeadcount(stale, totalRunning int) string {
	noun := "running agents"
	if totalRunning == 1 || (totalRunning <= 0 && stale == 1) {
		noun = "running agent"
	}
	if totalRunning > stale {
		return fmt.Sprintf("%d of %d %s", stale, totalRunning, noun)
	}
	return fmt.Sprintf("%d %s", stale, noun)
}

// describeDrift summarizes one agent's drift for the prompt. Both halves
// arrive pre-redacted from internal/agent — env as key names, argv as a
// per-flag summary with free-form values elided — so this only formats.
func describeDrift(s agent.StaleAgent) string {
	var parts []string
	if keys := envDriftKeys(s); keys != "" {
		parts = append(parts, "env: "+keys)
	}
	if len(s.ArgsChanged) > 0 {
		parts = append(parts, "args: "+strings.Join(s.ArgsChanged, ", "))
	}
	if len(parts) == 0 {
		return "config changed"
	}
	return strings.Join(parts, "  ")
}

func envDriftKeys(s agent.StaleAgent) string {
	var keys []string
	for _, k := range s.EnvAdded {
		keys = append(keys, "+"+k)
	}
	for _, k := range s.EnvChanged {
		keys = append(keys, "~"+k)
	}
	for _, k := range s.EnvRemoved {
		keys = append(keys, "-"+k)
	}
	return strings.Join(keys, " ")
}

// discardPendingInput drops what was typed before a question, so an early
// Enter cannot answer it: the tty's input queue and reader's buffer.
func discardPendingInput(reader *bufio.Reader, flushTTY func() error) {
	if err := flushTTY(); err != nil {
		warn.Printf("Could not discard earlier input: %v\n", err)
	}
	// Discarding what is already buffered cannot fail.
	_, _ = reader.Discard(reader.Buffered())
}
