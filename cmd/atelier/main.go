// Command atelier is the Atelier core's command line. It stays thin: the logic
// lives in internal packages that know nothing about flags or terminals.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/system"
	"github.com/jeremytondo/atelier/internal/version"
)

func init() {
	// Commands are listed in the order they're added. Set once, as concurrent
	// runs in tests would race on it.
	cobra.EnableCommandSorting = false
}

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		var exit exitError
		if errors.As(err, &exit) {
			os.Exit(exit.code)
		}
		fmt.Fprintln(os.Stderr, "atelier:", err)
		os.Exit(1)
	}
}

// exitError ends the process with a code. Its message has already been shown.
type exitError struct{ code int }

func (e exitError) Error() string { return fmt.Sprintf("exit status %d", e.code) }

// run executes the command tree with the standard streams injected, so tests
// can drive it. Errors return here, so main owns the exit.
func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if args == nil {
		// SetArgs(nil) would make Cobra fall back to os.Args.
		args = []string{}
	}
	root := newRootCmd(args)
	root.SetIn(stdin)
	root.SetOut(stdout)
	root.SetErr(stderr)
	root.SetArgs(args)
	return root.ExecuteContext(ctx)
}

// newRootCmd builds the command tree for args, which root-level flag errors
// are reported for.
func newRootCmd(args []string) *cobra.Command {
	root := &cobra.Command{
		Use:   "atelier",
		Short: "The Atelier core",
		Long: `The Atelier core sets up and manages the machines of an Atelier
development environment.`,
		// Errors surface once, prefixed "atelier:" in main.
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.NoArgs,
	}
	g := &globalFlags{}
	g.register(root)
	root.AddCommand(newSetupCmd(g))
	g.attach(root, args, newOSCmd(g))
	root.AddCommand(newVersionCmd(g))
	g.attach(root, args, newServerCmd(g), newStatusCmd(g), newWhoamiCmd(g), newAPICmd(g), newEventsCmd(g), newOpCmd(g), newFleetCmd(g), newServiceCmd(g), newDoctorCmd(g), newSkillCmd(g))
	return root
}

// atelierLinux and buildInfo are held in variables so tests can replace the
// machine's own image and binary build metadata.
var (
	atelierLinux = system.AtelierLinux
	buildInfo    = version.Current
)

func newVersionCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the versions of the parts of Atelier on this machine",
		Args:  cobra.NoArgs,
		// Another machine's versions are atelier -H <host> status's.
		PersistentPreRunE: g.refuseHost,
		RunE: func(cmd *cobra.Command, _ []string) error {
			info := buildInfo()
			rows := [][2]string{{"Atelier Core", info.Version}}
			if info.Commit != "" {
				rows = append(rows, [2]string{"Commit", formatCommit(info.Commit, info.Dirty)})
			}
			if image, ok := atelierLinux(); ok {
				rows = append(rows, [2]string{"Atelier OS", image})
			}
			_, err := fmt.Fprint(cmd.OutOrStdout(), columns(rows))
			return err
		},
	}
}

// formatCommit formats a build commit SHA for human-readable output,
// annotating dirty working-tree builds.
func formatCommit(commit string, dirty bool) string {
	if dirty {
		return commit + " (dirty)"
	}
	return commit
}

// columns lines up name and version pairs, two spaces apart.
func columns(rows [][2]string) string {
	width := 0
	for _, row := range rows {
		width = max(width, len(row[0]))
	}
	var out strings.Builder
	for _, row := range rows {
		line := fmt.Sprintf("%-*s  %s", width, row[0], row[1])
		out.WriteString(strings.TrimRight(line, " ") + "\n")
	}
	return out.String()
}
