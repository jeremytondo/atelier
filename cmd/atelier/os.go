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

// rebootWait bounds how long os reboot waits to learn whether os.reboot
// failed, and how long a change that ended after its reboot started waits
// to learn whether its server is still up. A var so tests can shorten it.
var rebootWait = 5 * time.Second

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
waits for the op and prints it as op wait does, with op wait's exit codes.
With --reboot, once the op's log says it's rebooting, a server that goes
away went down with the machine: that exits 0, printing the op as last seen
with --json.`,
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
With -H naming another server, it calls os.reboot and waits a few seconds (at
most --timeout) to see it fail, which exits 8, as op wait does. Otherwise it
exits 0: the machine is rebooting. --json prints the op as op wait does;
"done": false, with state running, means its server went down with the
machine, or is about to. Once the machine is back, atelier -H HOST os shows
what it booted.`,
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

// changeRemotely starts method's op on the target server, then follows it
// until it ends, printing its log, and shows the machine's status; with
// --json, it prints the op as op wait does instead. Either way it exits as
// op wait does. reboot says the change reboots the machine, whose server
// then goes down, usually before the op ends: once the op's log says it's
// rebooting, losing the server is the reboot, which exits 0.
func changeRemotely(g *globalFlags, cmd *cobra.Command, method string, params any, reboot bool) error {
	_, s, err := g.callSnapshot(cmd, 0, method, params)
	if err != nil {
		return err
	}
	if g.json && !reboot {
		err := g.waitOp(cmd, s.OpID, op.MaxWait)
		if disconnected(err) {
			return lostOp(g, s.OpID, err, false)
		}
		return err
	}
	// With --json, follow the log without printing it, only to see the
	// reboot start.
	out := io.Discard
	if !g.json {
		out = cmd.OutOrStdout()
		fmt.Fprintf(out, "Started %s as op %s on %s.\n", method, s.OpID, g.target())
	}
	rebooting := false
	final, err := g.streamLogs(cmd, s.OpID, out, func(l op.LogLine) {
		if reboot && l.Stream == op.Info && strings.HasPrefix(l.Line, osapi.RebootLogPrefix) {
			rebooting = true
		}
	})
	switch {
	case final == nil && err == nil:
		fmt.Fprintf(cmd.ErrOrStderr(), "atelier: stopped following op %s, which keeps running; atelier -H %s op wait %s waits for it\n", s.OpID, g.target(), s.OpID)
		return nil
	case final == nil && disconnected(err):
		if rebooting {
			return rebooted(g, cmd, s)
		}
		return lostOp(g, s.OpID, err, reboot)
	case err != nil:
		return err
	}
	last := s
	last.State, last.Result, last.Error = final.State, final.Result, final.Error
	// bootc may fail, killed, or the op end canceled, as the machine goes
	// down; or the reboot may really have failed. Only the server can say.
	if rebooting && (final.State == op.Failed || final.State == op.Canceled) && serverGone(g, cmd) {
		return rebooted(g, cmd, last)
	}
	if g.json {
		err := g.waitOp(cmd, s.OpID, 0)
		if rebooting && disconnected(err) {
			return rebooted(g, cmd, last)
		}
		return err
	}
	if final.State == op.Succeeded {
		if err := printResult(out, final.Result); err != nil {
			return err
		}
	}
	return g.opEnded(cmd, *final, "")
}

// rebooted reports that the target went down as it rebooted, after op last,
// the op as last seen: as op wait prints it, with --json.
func rebooted(g *globalFlags, cmd *cobra.Command, last op.Snapshot) error {
	if g.json {
		return printValue(cmd.OutOrStdout(), op.Waited{Snapshot: last, Done: last.Done()})
	}
	target := g.target()
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s went away as it rebooted into the change (op %s). Once it's back, atelier -H %s os shows what it booted.\n", target, last.OpID, target)
	return err
}

// serverGone reports whether the target's server no longer answers, within
// rebootWait.
func serverGone(g *globalFlags, cmd *cobra.Command) bool {
	_, err := g.within(rebootWait).call(cmd, "server.status", nil)
	return disconnected(err)
}

// within is g with --timeout at most wait, and wait when it's 0.
func (g *globalFlags) within(wait time.Duration) *globalFlags {
	bounded := *g
	if bounded.timeout <= 0 || bounded.timeout > wait {
		bounded.timeout = wait
	}
	return &bounded
}

// rebootRemotely starts os.reboot, then waits briefly to see it fail, rather
// than reporting a reboot that never happens. A server that goes away
// meanwhile went down with the machine.
func rebootRemotely(g *globalFlags, cmd *cobra.Command) error {
	_, s, err := g.callSnapshot(cmd, 0, "os.reboot", nil)
	if err != nil {
		return err
	}
	b := g.within(rebootWait)
	waited := op.Waited{Snapshot: s}
	result, w, err := b.callSnapshot(cmd, b.timeout, "op.wait", op.WaitParams{OpID: s.OpID, Timeout: b.timeout.String()})
	switch {
	case disconnected(err):
	case err != nil:
		return err
	default:
		if err := json.Unmarshal(result, &waited); err != nil {
			return rpc.Errorf(rpc.CodeInternal, "decoding op.wait: %v", err)
		}
		s = w
	}
	if g.json {
		if err := printValue(cmd.OutOrStdout(), waited); err != nil {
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

// lostOp is the error for losing the target's server, from err, before op id
// ended or started rebooting: the op may still be running. reboot says the
// change was to reboot, so the machine may also be rebooting.
func lostOp(g *globalFlags, id string, err error, reboot bool) error {
	target := g.target()
	hint := fmt.Sprintf("atelier -H %s op wait %s", target, id)
	if reboot {
		hint += fmt.Sprintf(", or, if it rebooted, atelier -H %s os once it's back", target)
	}
	return rpc.Errorf(rpc.CodeUnavailable, "lost op %s on %s (%s); it may still be running: %s", id, target, rpc.AsError(err).Message, hint)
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
