package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/command"
	"github.com/jeremytondo/atelier/internal/integrations/bootc"
	"github.com/jeremytondo/atelier/internal/linux"
	"github.com/jeremytondo/atelier/internal/osapi"
	"github.com/jeremytondo/atelier/internal/rpc"
)

// Tests replace both probes so they never run sudo or bootc.
var localBootc = func(streams command.Streams) bootc.Bootc { return bootc.Bootc{Streams: streams} }
var osTerminal = isTerminal

func (g *globalFlags) directOS(cmd *cobra.Command, method string, params map[string]any) error {
	if !client.IsLocal(g.server) {
		return rpc.Errorf(rpc.CodeBadRequest, "--direct works on this machine only. The selected server is %q. Pass -S local to override -S or $ATELIER_SERVER", g.server)
	}
	if _, ok := atelierLinux(); !ok {
		return rpc.NewError(rpc.CodeNotSupported, "this machine doesn't run Atelier OS")
	}

	ctx := cmd.Context()
	out := cmd.OutOrStdout()
	var stderr strings.Builder
	streams := command.Streams{Stdout: out, Stderr: io.MultiWriter(cmd.ErrOrStderr(), &stderr)}
	if g.json {
		streams.Stdout, streams.Stderr = io.Discard, &stderr
	} else if osTerminal(cmd.InOrStdin()) {
		streams.Stdin = cmd.InOrStdin()
	}
	b := localBootc(streams)
	b.NoPrompt = streams.Stdin == nil
	ui := &osUI{out: streams.Stdout, reboot: params["reboot"] == true}
	m := linux.Machine{Bootc: b, UI: ui}

	// A reboot can take bootc away. As on the server, report what we
	// know before requesting one and never claim the new image booted.
	var before linux.State
	var err error
	if method == "os.status" || method == "os.reboot" || (g.json && ui.reboot) {
		before, err = m.State(ctx)
		if err != nil {
			return directOSError(err)
		}
	}

	switch method {
	case "os.status":
		status := osapi.StatusOf(before)
		if g.json {
			return printValue(out, status)
		}
		return printOSStatus(out, status)
	case "os.update":
		err = m.Update(ctx)
	case "os.switch":
		err = m.Switch(ctx, params["channel"].(string))
	case "os.rollback":
		err = m.Rollback(ctx)
	case "os.reboot":
		err = b.Reboot(ctx)
	default:
		return rpc.Errorf(rpc.CodeNotSupported, "no direct mode for %s", method)
	}
	if err != nil {
		if detail := strings.TrimSpace(stderr.String()); detail != "" {
			err = fmt.Errorf("%w: %s", err, detail)
		}
		return directOSError(err)
	}
	if !g.json {
		if method == "os.reboot" || ui.rebooting != "" {
			ui.Say("Reboot requested. Check what booted with atelier -S local os status --direct after reconnecting.")
		}
		return nil
	}
	if method == "os.reboot" {
		return printValue(out, osapi.Result{Status: osapi.StatusOf(before), Rebooting: true})
	}
	if ui.rebooting != "" {
		return printValue(out, osapi.RebootResult(before, method, ui.rebooting))
	}
	after, err := m.State(ctx)
	if err != nil {
		return directOSError(fmt.Errorf("the change completed but reading status afterwards failed: %w", err))
	}
	return printValue(out, osapi.Result{Status: osapi.StatusOf(after)})
}

func directOSError(err error) error {
	if osapi.SudoRefused(err) {
		return rpc.Errorf(rpc.CodeRefused, "%v. Direct recovery requires sudo access. Run without --json on a terminal to let sudo prompt", err)
	}
	return err
}

type osUI struct {
	out       io.Writer
	reboot    bool
	rebooting string
}

func (u *osUI) Say(message string) { fmt.Fprintln(u.out, message) }

func (u *osUI) Reboot(entry *bootc.Entry) (bool, error) {
	if u.reboot {
		u.rebooting = entry.Version()
	}
	return u.reboot, nil
}
