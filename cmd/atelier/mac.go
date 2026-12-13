package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/macapp"
)

// Tests use a disposable helper even on a machine that has Atelier.app.
var macHelper = macapp.Local

func macCmd(g *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "mac",
		Short: "Control the Mac workspace or recover the local app",
		RunE:  g.group,
	}
	cmd.AddCommand(
		macRecoveryCmd(g, "quit", "Quit the local Mac app once its current command finishes"),
		macRecoveryCmd(g, "restart", "Restart the local Mac app as the installed build, leaving a closed app closed"),
	)
	addMacLiveCommands(cmd, g)
	return cmd
}

func macRecoveryCmd(g *globalFlags, action, summary string) *cobra.Command {
	return &cobra.Command{
		Use:   action + " [--json]",
		Short: summary,
		Long: summary + `. Works without a server.
Use atelier server restart to restart the local server. A closed app makes
restart a successful no-op and quit returns not_found (3). An app already
quitting stays closed. If a command stays busy, the wait times out (6).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			result, err := macHelper().Recover(cmd.Context(), action)
			if err != nil {
				return err
			}
			if g.json {
				return printValue(cmd.OutOrStdout(), result)
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), result.Message)
			return err
		},
	}
}
