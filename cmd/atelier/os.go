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

// rebootWait bounds how long os reboot waits, with --timeout 0, to learn
// whether os.reboot failed.
const rebootWait = 5 * time.Second

// rebootStage starts the line os.* logs just before it reboots.
const rebootStage = "Rebooting into "

// localBootc is what runs bootc on this machine, sharing streams with the
// user. Tests replace it, so they never run sudo or bootc.
var localBootc = func(streams command.Streams) bootc.Bootc { return bootc.Bootc{Streams: streams} }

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
			machine, err := newLocalMachine(g, cmd, "os.update", reboot)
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
			machine, err := newLocalMachine(g, cmd, "os.switch", reboot)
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
			machine, err := newLocalMachine(g, cmd, "os.rollback", reboot)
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
With -H naming another server, it calls os.reboot and waits, up to --timeout,
to see it fail (exit 8, as op wait's), or the server go down with the machine:
--json prints its op. Once the machine is back, atelier -H HOST os shows what
it booted.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if remoteOS(g) {
				return rebootRemotely(g, cmd)
			}
			machine, err := newLocalMachine(g, cmd, "os.reboot", false)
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
// this machine: only a server runs changes as ops, here method.
func newLocalMachine(g *globalFlags, cmd *cobra.Command, method string, reboot bool) (linux.Machine, error) {
	if g.json {
		// -H can't name this machine's own server over the tailnet, whose
		// listener refuses calls from the machine itself.
		return linux.Machine{}, rpc.Errorf(rpc.CodeBadRequest, "%s --json reports the change's op, which only a server runs; for this machine's server, use atelier api call %s and atelier op wait, or drop --json to run bootc here", cmd.CommandPath(), method)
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
		Bootc: localBootc(command.Streams{Stdin: stdin, Stdout: stdout, Stderr: cmd.ErrOrStderr()}),
		UI:    &osUI{in: bufio.NewReader(stdin), out: stdout, reboot: reboot, interactive: isTerminal(stdin)},
	}, nil
}

// changeRemotely starts method's op on the target server. With --json it
// waits for the op and prints it, as op wait does; otherwise it follows the
// op's log until the op ends, then shows the machine's status. Either way
// it exits as op wait does. reboot says the change reboots the machine,
// whose server then goes away, perhaps before the op ends.
func changeRemotely(g *globalFlags, cmd *cobra.Command, method string, params any, reboot bool) error {
	_, s, err := g.callSnapshot(cmd, 0, method, params)
	if err != nil {
		return err
	}
	if g.json {
		// op.wait's answer carries no log, so it can't tell a reboot from
		// any other lost connection.
		err := g.waitOp(cmd, s.OpID, op.MaxWait)
		if disconnected(err) {
			return lostOp(g, cmd, s.OpID, err, false)
		}
		return err
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "Started %s as op %s on %s.\n", method, s.OpID, g.target())
	// rebooting is whether the op has reached its reboot, which takes the
	// server down with the machine.
	rebooting := false
	final, err := g.streamLogs(cmd, s.OpID, func(l op.LogLine) {
		if reboot && l.Stream == op.Info && strings.HasPrefix(l.Line, rebootStage) {
			rebooting = true
		}
	})
	switch {
	case final == nil && err == nil:
		fmt.Fprintf(cmd.ErrOrStderr(), "atelier: stopped following op %s, which keeps running; atelier -H %s op wait %s waits for it\n", s.OpID, g.target(), s.OpID)
		return nil
	case final == nil && disconnected(err):
		return lostOp(g, cmd, s.OpID, err, rebooting)
	case err != nil:
		return err
	case final.State == op.Canceled && rebooting:
		// The server shut down for the reboot, and stopped waiting for bootc.
		return lostOp(g, cmd, s.OpID, nil, true)
	case final.State == op.Succeeded:
		if err := printResult(out, final.Result); err != nil {
			return err
		}
	}
	return g.opEnded(cmd, *final, "")
}

// rebootRemotely starts os.reboot, then waits briefly to see it fail, rather
// than reporting a reboot that never happens. A server that goes away
// meanwhile went down with the machine.
func rebootRemotely(g *globalFlags, cmd *cobra.Command) error {
	result, s, err := g.callSnapshot(cmd, 0, "os.reboot", nil)
	if err != nil {
		return err
	}
	wait := g.timeout
	if wait <= 0 {
		wait = rebootWait
	}
	waited, w, err := g.callSnapshot(cmd, wait, "op.wait", op.WaitParams{OpID: s.OpID, Timeout: wait.String()})
	switch {
	case disconnected(err):
	case err != nil:
		return err
	default:
		result, s = waited, w
	}
	if g.json {
		if err := printJSON(cmd.OutOrStdout(), result); err != nil {
			return err
		}
	}
	if s.State == op.Failed {
		return g.opEnded(cmd, s, "")
	}
	if !g.json {
		fmt.Fprintf(cmd.OutOrStdout(), "Rebooting %s (op %s). Once it's back, atelier -H %s os shows what it booted.\n", g.target(), s.OpID, g.target())
	}
	return nil
}

// disconnected reports whether err is losing the target's server, which
// can't be reached (unavailable) or doesn't answer (timeout), as when it
// goes down.
func disconnected(err error) bool {
	var exit exitError
	if err == nil || errors.As(err, &exit) {
		return false
	}
	code := rpc.AsError(err).Data.Code
	return code == rpc.CodeUnavailable || code == rpc.CodeTimeout
}

// lostOp reports losing the target's server, from err, while op id ran.
// rebooting says the op had reached its reboot, so the server went down with
// the machine, as expected: lostOp says so, and returns nil. Otherwise the op
// may still be running, and lostOp fails with unavailable, saying how to wait
// for it.
func lostOp(g *globalFlags, cmd *cobra.Command, id string, err error, rebooting bool) error {
	target := g.target()
	if rebooting {
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s went away as it rebooted into the change (op %s). Once it's back, atelier -H %s os shows what it booted.\n", target, id, target)
		return err
	}
	return rpc.Errorf(rpc.CodeUnavailable, "lost op %s on %s (%s); it may still be running: atelier -H %s op wait %s", id, target, rpc.AsError(err).Message, target, id)
}

// printResult shows a change's result, the machine's status once it's
// made, if the op has one.
func printResult(w io.Writer, result json.RawMessage) error {
	var r osapi.Result
	if json.Unmarshal(result, &r) != nil || r.Booted == "" {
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
