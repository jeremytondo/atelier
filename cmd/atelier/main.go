// Command atelier is the Atelier core's command line. It stays thin: the logic
// lives in internal packages that know nothing about flags or terminals.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/mactest"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/system"
	"github.com/jeremytondo/atelier/internal/version"
)

func init() {
	// Commands are listed in the order they're added. Set once, as concurrent
	// runs in tests would race on it.
	cobra.EnableCommandSorting = false
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == mactest.GuardArg {
		os.Exit(mactest.Guard())
	}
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

// newRootCmd keeps args so flag errors can honor --json anywhere on the line.
func newRootCmd(args []string) *cobra.Command {
	root := &cobra.Command{
		Use:   "atelier",
		Short: "The Atelier CLI and server",
		Long: `The Atelier CLI manages machines through their Atelier servers.
Commands run here by default. Use --host NAME, repeat it for a subset,
or select @self or @all. Hosts and tools compare default to all machines.
Use --endpoint for one exact address and ATELIER_SOCKET for a local socket.`,
		// Errors surface once, prefixed "atelier:" in main.
		SilenceUsage:  true,
		SilenceErrors: true,
		// group rejects an unknown command; with any other Args, or none,
		// Cobra would reject it first, as plain text.
		Args: cobra.ArbitraryArgs,
	}
	g := &globalFlags{}
	// The root is a group, like the others. It isn't attached, as setup
	// isn't, so it reports its own errors through fail.
	root.RunE = func(cmd *cobra.Command, args []string) error {
		if err := g.group(cmd, args); err != nil {
			return g.fail(cmd, err)
		}
		return nil
	}
	g.register(root, args)
	root.AddCommand(newSetupCmd(g))
	g.attach(root,
		newOSCmd(g), newVersionCmd(g), newServerCmd(g), newHostsCmd(g), newStatusCmd(g), newWhoamiCmd(g),
		newAPICmd(g), newEventsCmd(g), newJobCmd(g), newActivityCmd(g), newServiceCmd(g),
		newCopyCmd(g), newToolsCmd(g), newUpdateCmd(g), macCmd(g), newDoctorCmd(g), newSkillCmd(g),
	)
	g.attachBuiltins(root)
	return root
}

// attachBuiltins makes Cobra's own help and completion commands now,
// rather than as it runs, so they report errors as attached commands do
// and refuse --json, since they print help and shell scripts. The --help
// flag still shows help, with --json or without: help was asked for.
func (g *globalFlags) attachBuiltins(root *cobra.Command) {
	// Completion's scripts go to the writer its command is made with: the
	// root's, whichever it is once they're written, not os.Stdout now.
	root.SetOut(rootOut{root})
	root.InitDefaultCompletionCmd()
	root.SetOut(nil)
	// Help goes last, where Cobra puts it again as it runs, so the surface
	// lists commands in the order atelier --help does.
	root.InitDefaultHelpCmd()
	for _, cmd := range root.Commands() {
		switch cmd.Name() {
		case "help":
			// It takes the path of the command to show help for.
			cmd.Args = cobra.ArbitraryArgs
			g.plainText(cmd, "prints help")
		case "completion":
			// A group like the others: unknown shells get g.group's hint.
			cmd.Args = nil
			cmd.RunE = g.group
			for _, shell := range cmd.Commands() {
				g.plainText(shell, "prints a shell script")
			}
		default:
			continue
		}
		g.wrap(cmd)
	}
}

// rootOut writes to root's standard output, as it is at the time.
type rootOut struct{ root *cobra.Command }

func (w rootOut) Write(p []byte) (int, error) { return w.root.OutOrStdout().Write(p) }

// atelierLinux and buildInfo are held in variables so tests can replace the
// machine's own image and binary build metadata.
var (
	atelierLinux = system.AtelierLinux
	buildInfo    = version.Current
)

// callInto calls method, without params, and decodes its result into v.
func (g *globalFlags) callInto(cmd *cobra.Command, method string, v any) error {
	result, err := g.call(cmd, method, nil)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(result, v); err != nil {
		return rpc.Errorf(rpc.CodeInternal, "decoding %s: %v", method, err)
	}
	return nil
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
