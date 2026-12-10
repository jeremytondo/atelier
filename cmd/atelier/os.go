package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/command"
	"github.com/jeremytondo/atelier/internal/integrations/bootc"
	"github.com/jeremytondo/atelier/internal/linux"
	"github.com/jeremytondo/atelier/internal/op"
	"github.com/jeremytondo/atelier/internal/osapi"
	"github.com/jeremytondo/atelier/internal/rpc"
)

// osWait is how long each op.wait for a remote os change waits, before
// atelier os waits again, up to op.MaxWait in all.
const osWait = 10 * time.Minute

func newOSCmd(g *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "os [-H HOST] [--json]",
		Short: "Show and manage a machine's Atelier OS system",
		Long: `Shows the version the machine runs, any downloaded update, the version a
rollback returns to, and the channel the machine follows: stable, dev or a
release it stays on. --json prints os.status's result.

On this machine (no -H, or -H local), atelier os runs bootc itself, through
sudo, so it works without a running server. update, channel and rollback
prepare their change, then ask before rebooting into it. --reboot reboots
without asking. Without a terminal to ask on, they never reboot unless
--reboot is given, and the change starts at the next reboot.

With -H, or $ATELIER_HOST, naming another server, atelier os calls its os.*
methods instead: os.status, os.update, os.switch, os.rollback and os.reboot.
Nothing asks there: a change reboots only with --reboot. A change follows its
op's log until it ends, then shows the machine's status; with --json it
waits for the op and prints it as op wait does, with op wait's exit codes.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			status, printed, err := osStatus(g, cmd)
			if printed || err != nil {
				return err
			}
			_, err = fmt.Fprint(cmd.OutOrStdout(), columns(statusRows(status)))
			return err
		},
	}
	cmd.AddCommand(newOSUpdateCmd(g), newOSChannelCmd(g), newOSRollbackCmd(g), newOSRebootCmd(g))
	return cmd
}

func newOSUpdateCmd(g *globalFlags) *cobra.Command {
	var reboot bool
	cmd := &cobra.Command{
		Use:   "update [--reboot] [--json]",
		Short: "Apply the downloaded update, downloading one first if none is waiting",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if remoteOS(g) {
				return changeRemotely(g, cmd, "os.update", osapi.ChangeParams{Reboot: reboot}, reboot)
			}
			machine, err := newLocalMachine(g, cmd, reboot)
			if err != nil {
				return err
			}
			return machine.Update(cmd.Context())
		},
	}
	addRebootFlag(cmd, &reboot)
	return cmd
}

func newOSChannelCmd(g *globalFlags) *cobra.Command {
	var reboot bool
	cmd := &cobra.Command{
		Use:   "channel [stable|dev|vX.Y.Z] [--reboot] [--json]",
		Short: "Show the channel the machine follows, or switch it",
		Long: `Without a channel, shows the one the machine follows (with --json, prints
os.status's result). With one, switches to it: stable for releases, dev for
builds of main or a branch, or a release such as v0.2.1, which the machine
then stays on until it switches back.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				status, printed, err := osStatus(g, cmd)
				if printed || err != nil {
					return err
				}
				_, err = fmt.Fprintln(cmd.OutOrStdout(), status.Channel)
				return err
			}
			channel, err := linux.ParseChannel(args[0])
			if err != nil {
				return rpc.NewError(rpc.CodeBadRequest, err.Error())
			}
			if remoteOS(g) {
				return changeRemotely(g, cmd, "os.switch", osapi.SwitchParams{Channel: channel, Reboot: reboot}, reboot)
			}
			machine, err := newLocalMachine(g, cmd, reboot)
			if err != nil {
				return err
			}
			return machine.Switch(cmd.Context(), channel)
		},
	}
	addRebootFlag(cmd, &reboot)
	return cmd
}

func newOSRollbackCmd(g *globalFlags) *cobra.Command {
	var reboot bool
	cmd := &cobra.Command{
		Use:   "rollback [--reboot] [--json]",
		Short: "Boot the previous version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if remoteOS(g) {
				return changeRemotely(g, cmd, "os.rollback", osapi.ChangeParams{Reboot: reboot}, reboot)
			}
			machine, err := newLocalMachine(g, cmd, reboot)
			if err != nil {
				return err
			}
			return machine.Rollback(cmd.Context())
		},
	}
	addRebootFlag(cmd, &reboot)
	return cmd
}

func newOSRebootCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "reboot [--json]",
		Short: "Reboot now, into whatever is staged for the next boot",
		Long: `Reboots the machine now, without asking, whether or not anything is staged.
With -H naming another server, it calls os.reboot and returns at once, since
the server goes down with the machine: --json prints its op. Once the machine
is back, atelier -H HOST os shows what it booted.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if remoteOS(g) {
				result, s, err := g.callSnapshot(cmd, 0, "os.reboot", nil)
				if err != nil {
					return err
				}
				if g.json {
					return printJSON(cmd.OutOrStdout(), result)
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Rebooting %s (op %s); its server goes down with it. Once it's back, atelier -H %s os shows what it booted.\n", g.target(), s.OpID, g.target())
				return err
			}
			machine, err := newLocalMachine(g, cmd, false)
			if err != nil {
				return err
			}
			state, err := machine.State(cmd.Context())
			if err != nil {
				return err
			}
			next := state.Next
			if next == "" {
				next = state.Booted
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Rebooting into %s.\n", next)
			return machine.Bootc.Reboot(cmd.Context())
		},
	}
}

func addRebootFlag(cmd *cobra.Command, reboot *bool) {
	cmd.Flags().BoolVar(reboot, "reboot", false, "reboot into the change without asking")
}

// remoteOS reports whether atelier os acts on another server, through os.*,
// rather than on this machine, through bootc.
func remoteOS(g *globalFlags) bool { return !client.IsLocal(g.target()) }

// osStatus reads the machine's status: through os.status from another
// server, or bootc on this machine. With --json it prints the status, as
// os.status's result, and reports printed.
func osStatus(g *globalFlags, cmd *cobra.Command) (status osapi.Status, printed bool, err error) {
	if remoteOS(g) {
		return callOrPrint[osapi.Status](g, cmd, "os.status", nil)
	}
	machine, err := newMachine(cmd, false)
	if err != nil {
		return status, false, err
	}
	state, err := machine.State(cmd.Context())
	if err != nil {
		return status, false, err
	}
	status = osapi.StatusOf(state)
	if g.json {
		return status, true, printValue(cmd.OutOrStdout(), status)
	}
	return status, false, nil
}

// newLocalMachine is newMachine for a change, which --json can't report on
// this machine: only a server runs changes as ops.
func newLocalMachine(g *globalFlags, cmd *cobra.Command, reboot bool) (linux.Machine, error) {
	if g.json {
		return linux.Machine{}, rpc.Errorf(rpc.CodeBadRequest, "%s --json reports the change's op, which only a server runs; target one with -H, or drop --json to run bootc here", cmd.CommandPath())
	}
	return newMachine(cmd, reboot)
}

// newMachine is the machine's system, when it runs Atelier OS.
func newMachine(cmd *cobra.Command, reboot bool) (linux.Machine, error) {
	if _, ok := atelierLinux(); !ok {
		return linux.Machine{}, rpc.NewError(rpc.CodeNotSupported, "this machine doesn't run Atelier OS, so atelier os has nothing to manage")
	}
	stdin, stdout := cmd.InOrStdin(), cmd.OutOrStdout()
	return linux.Machine{
		Bootc: bootc.Bootc{Streams: command.Streams{Stdin: stdin, Stdout: stdout, Stderr: cmd.ErrOrStderr()}},
		UI:    &osUI{in: bufio.NewReader(stdin), out: stdout, reboot: reboot, interactive: isTerminal(stdin)},
	}, nil
}

// changeRemotely starts method's op on the target server. With --json it
// waits for the op and prints it, as op wait does; otherwise it follows the
// op's log until the op ends, then shows the machine's status. Either way
// it exits as op wait does. reboot says the change reboots the machine,
// whose server may then go away before the op ends.
func changeRemotely(g *globalFlags, cmd *cobra.Command, method string, params any, reboot bool) error {
	_, s, err := g.callSnapshot(cmd, 0, method, params)
	if err != nil {
		return err
	}
	if g.json {
		return waitRemotely(g, cmd, s.OpID, reboot)
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "Started %s as op %s on %s.\n", method, s.OpID, g.target())
	final, err := g.followLogs(cmd, s.OpID)
	var exit exitError
	switch {
	case final != nil && err == nil:
		return printResult(out, final.Result)
	case final != nil || errors.As(err, &exit):
		return err
	case err == nil:
		// Interrupted.
		fmt.Fprintf(cmd.ErrOrStderr(), "atelier: stopped following op %s, which keeps running; atelier -H %s op wait %s waits for it\n", s.OpID, g.target(), s.OpID)
		return nil
	case reboot && rpc.AsError(err).Data.Code == rpc.CodeUnavailable:
		_, err := fmt.Fprintf(out, "%s went away before op %s ended, as it does when it reboots into the change. Once it's back, atelier -H %s os shows what it booted.\n", g.target(), s.OpID, g.target())
		return err
	}
	return err
}

// waitRemotely waits for op id, up to op.MaxWait, then prints it as op wait
// --json does, and exits as op wait does.
func waitRemotely(g *globalFlags, cmd *cobra.Command, id string, reboot bool) error {
	for waited := osWait; ; waited += osWait {
		result, s, err := g.callSnapshot(cmd, osWait, "op.wait", op.WaitParams{OpID: id, Timeout: osWait.String()})
		if err != nil {
			if e := rpc.AsError(err); reboot && e.Data.Code == rpc.CodeUnavailable {
				return rpc.Errorf(rpc.CodeUnavailable, "%s went away before op %s ended, as it does when it reboots into the change; once it's back, atelier -H %s os --json shows what it booted (%s)", g.target(), id, g.target(), e.Message)
			}
			return err
		}
		if s.Done() || waited >= op.MaxWait {
			if err := printJSON(cmd.OutOrStdout(), result); err != nil {
				return err
			}
			return g.opEnded(cmd, s, fmt.Sprintf("is still running after %s", op.MaxWait))
		}
	}
}

// printResult shows a change's result, the machine's status once it's
// made, if the op has one.
func printResult(w io.Writer, result json.RawMessage) error {
	var r osapi.Result
	if len(result) == 0 || string(result) == "null" || json.Unmarshal(result, &r) != nil || r.Booted == "" {
		return nil
	}
	_, err := fmt.Fprint(w, "\n"+columns(statusRows(r.Status)))
	return err
}

func statusRows(status osapi.Status) [][2]string {
	rows := [][2]string{{"Channel", status.Channel}, {"Booted", status.Booted}}
	if status.Downloaded != "" {
		rows = append(rows, [2]string{"Downloaded", status.Downloaded})
	}
	switch {
	case status.StagedIsRollback:
		rows = append(rows, [2]string{"Next boot", status.Staged + " (rollback)"})
	case status.Staged != "":
		rows = append(rows, [2]string{"Next boot", status.Staged})
	}
	if status.Rollback != "" {
		rows = append(rows, [2]string{"Rollback", status.Rollback})
	}
	return rows
}

// osUI asks before rebooting. With --reboot it never asks, and with no one to
// ask it never reboots.
type osUI struct {
	in          *bufio.Reader
	out         io.Writer
	reboot      bool
	interactive bool
}

func (u *osUI) Say(message string) { fmt.Fprintln(u.out, message) }

func (u *osUI) Reboot(version string) bool {
	if u.reboot {
		return true
	}
	if !u.interactive {
		return false
	}
	fmt.Fprintf(u.out, "Reboot into %s now? [y/N] ", version)
	line, _ := u.in.ReadString('\n')
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes"
}
