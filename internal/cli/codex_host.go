package cli

import (
	"context"
	"errors"

	"github.com/blackpaw-studio/leo/internal/codexhost"
	"github.com/spf13/cobra"
)

// newCodexHostCmd is what a codex agent's pane runs in app-server mode; see
// internal/codexhost.
func newCodexHostCmd() *cobra.Command {
	return newCodexHostCmdWith(func(ctx context.Context, spec codexhost.Spec) (int, error) {
		return codexhost.Run(ctx, spec, codexhost.DefaultDeps())
	})
}

func newCodexHostCmdWith(run func(context.Context, codexhost.Spec) (int, error)) *cobra.Command {
	var socket, workspace string
	cmd := &cobra.Command{
		Use:    "codex-host --socket S --workspace W -- <codex> [args...]",
		Short:  "Run codex behind its own app-server (used by the agent supervisor)",
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.ArgsLenAtDash() != 0 || len(args) == 0 {
				return errors.New(`the codex command goes after "--"`)
			}
			code, err := run(cmd.Context(), codexhost.Spec{
				Socket: socket, Workspace: workspace, Codex: args[0], Args: args[1:],
			})
			if code == 0 {
				return err
			}
			if err == nil {
				err = errors.New("") // codex's own output is the report
			}
			return exitCodeError{code: code, err: err}
		},
	}
	cmd.Flags().StringVar(&socket, "socket", "", "app-server socket of this launch")
	cmd.Flags().StringVar(&workspace, "workspace", "", "agent workspace")
	_ = cmd.MarkFlagRequired("socket")
	return cmd
}
