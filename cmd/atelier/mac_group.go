package main

import "github.com/spf13/cobra"

func newMacCmd(g *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use: "mac", Short: "Control the Mac workspace through Atelier.app", RunE: g.group,
	}
	addMacLiveCommands(cmd, g)
	return cmd
}
