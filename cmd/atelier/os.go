package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/linux"
	"github.com/jeremytondo/atelier/internal/osapi"
	"github.com/jeremytondo/atelier/internal/rpc"
)

var osWait = job.MaxWait
var rebootWait = 15 * time.Minute

func newOSCmd(g *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "os",
		Short: "Show and manage a machine's Atelier OS system",
		Long: `Use os status to see the current channel, versions and reboot need.
All commands use the selected Atelier server, including local. Changes
wait for the job. With --json they print the job as job wait does.
Update, switch and rollback stage changes for the next boot unless
you pass reboot=true. A disconnect cannot confirm what booted.

For local recovery without a server, add --direct to run bootc through
sudo. Only an interactive terminal without --json can prompt for sudo.
Check status before repeating any change.`,
		Example: `  atelier os status
  atelier -S ws1 os switch channel=dev
  atelier os update reboot=true
  atelier -S local os status --direct`,
		RunE: g.group,
	}
	var direct bool
	cmd.PersistentFlags().BoolVar(&direct, "direct", false, "run locally without a server (sudo may prompt on a terminal without --json)")
	methods := osapi.CommandMethods()
	for _, name := range []string{"os.status", "os.update", "os.switch", "os.rollback", "os.reboot"} {
		def := methods[name]
		m := methodCommand{
			Method: def,
			Detail: def.Description,
			Dispatch: func(cmd *cobra.Command, params map[string]any, data json.RawMessage) error {
				if direct && noWait(cmd) {
					return rpc.NewError(rpc.CodeBadRequest, "--no-wait requires a server and cannot be combined with --direct")
				}
				if direct {
					return g.directOS(cmd, name, params)
				}
				raw, err := g.callMethod(cmd, methodCommand{Method: def}, params, data)
				if err != nil {
					return g.osError(err)
				}
				if name == "os.status" {
					if g.json {
						return printJSON(cmd.OutOrStdout(), raw)
					}
					var status osapi.Status
					if err := json.Unmarshal(raw, &status); err != nil {
						return rpc.Errorf(rpc.CodeInternal, "decoding os.status: %v", err)
					}
					return printOSStatus(cmd.OutOrStdout(), status)
				}
				if noWait(cmd) {
					return g.accepted(cmd, raw)
				}
				waiter := *g
				waiter.expectReboot = name == "os.reboot" || params["reboot"] == true
				return waiter.waitOS(cmd, name, raw)
			},
		}
		if name == "os.switch" {
			m.Example = "  atelier -S ws1 os switch channel=dev reboot=false"
			m.Validate = func(params map[string]any) error {
				if _, err := linux.ParseChannel(params["channel"].(string)); err != nil {
					return rpc.NewError(rpc.CodeBadRequest, err.Error()).WithField("channel")
				}
				return nil
			}
		}
		if name == "os.reboot" {
			m.Detail += "\nWaits up to 15m for verified reboot. A still-running job exits 10."
		}
		if name != "os.status" {
			m.Detail += `

Waits for the job (up to 24h for update, switch or rollback). --json prints the job as job wait does. With --direct,
there is no job and --json prints the change result. Check os status
after reconnecting to see what booted.`
		}
		sub := m.command(g)
		sub.Use += " [--direct]"
		cmd.AddCommand(sub)
	}
	return cmd
}

const directHint = "For local recovery, inspect the machine with atelier -S local os status --direct before making any changes. Run without --json on a terminal to let sudo prompt."

func (g *globalFlags) osError(err error) error {
	e := rpc.AsError(err)
	if e.Data.Acceptance == "" && client.IsLocal(g.server) && (e.Data.Code == rpc.CodeUnavailable || e.Data.Code == rpc.CodeTimeout || e.Data.Code == rpc.CodeRefused) {
		return rpc.Errorf(e.Data.Code, "%s. %s", e.Message, directHint)
	}
	return err
}

// waitOS preserves the server's actual outcome. Neither a reboot log nor
// losing the connection is evidence that the requested version booted.
func (g *globalFlags) waitOS(cmd *cobra.Command, method string, raw json.RawMessage) error {
	s, err := decodeSnapshot(method, raw)
	if err != nil || s.JobID == "" || s.Kind != method {
		return g.osError(rpc.Errorf(rpc.CodeUnavailable, "invalid job from %s. The change may have taken effect", method))
	}

	target := cmp.Or(g.server, "local")
	out := cmd.OutOrStdout()
	var result json.RawMessage
	var final job.Snapshot
	wait := osWait
	if g.json || method == "os.reboot" {
		if method == "os.reboot" {
			wait = rebootWait
		}
		result, final, err = g.checkedWait(cmd, s, wait)
		if err != nil {
			return err
		}
	} else {
		fmt.Fprintf(out, "Started %s as job %s on %s.\n", method, terminalField(s.JobID), terminalField(target))
		original := cmd.Context()
		ctx, cancel := context.WithTimeout(original, wait)
		cmd.SetContext(ctx)
		ended, streamErr := g.streamLogs(cmd, s.JobID, out, waitForOS)
		cmd.SetContext(original)
		expired := ctx.Err() == context.DeadlineExceeded
		cancel()
		switch {
		case ended != nil:
			final = *ended
		case expired:
			// Only the server can say whether the job is still running.
			_, final, err = g.checkedWait(cmd, s, 0)
			if err != nil {
				return err
			}
		case streamErr != nil:
			return g.waitError(s, wait, streamErr)
		default:
			return g.waitError(s, wait, context.Canceled)
		}
	}
	if final.JobID != s.JobID || final.Kind != method {
		return g.waitError(s, wait, rpc.NewError(rpc.CodeUnavailable, "the server returned a different job"))
	}
	if final.Error != nil && final.Error.Code == rpc.CodeRefused && client.IsLocal(g.server) {
		final.Error.Message += ". " + directHint
		if g.json {
			result, err = json.Marshal(job.Waited{Snapshot: final, Done: final.Done()})
			if err != nil {
				return err
			}
		}
	}
	if g.json {
		if err := g.printWait(cmd, result, final); err != nil {
			return err
		}
	} else if final.State != job.Succeeded && len(final.Result) > 0 {
		if err := g.printJob(out, final); err != nil {
			return err
		}
	} else if final.State == job.Succeeded && len(final.Result) != 0 {
		var r osapi.Result
		if err := json.Unmarshal(final.Result, &r); err != nil {
			return rpc.Errorf(rpc.CodeInternal, "decoding %s result: %v", method, err)
		}
		if r.Rebooting {
			hint := "Verify the original server before checking what booted."
			if terminalField(target) == target {
				hint = "Check what booted with atelier -S " + shellArg(target) + " os status."
			}
			_, err := fmt.Fprintf(out, "Reboot requested on %s (job %s). %s\n", terminalField(target), terminalField(s.JobID), hint)
			return err
		}
		fmt.Fprintln(out)
		return printOSStatus(out, r.Status)
	}
	return g.jobEnded(cmd, final, fmt.Sprintf("is still running after %s", wait))
}

func printOSStatus(out io.Writer, status osapi.Status) error {
	rows := [][2]string{{"Channel", status.Channel}, {"Booted", status.Booted}}
	if status.Downloaded != "" {
		rows = append(rows, [2]string{"Downloaded", status.Downloaded})
	}
	if status.Staged != "" {
		staged := status.Staged
		if status.StagedIsRollback {
			staged += " (rollback)"
		}
		rows = append(rows, [2]string{"Staged", staged})
	}
	if status.Rollback != "" {
		rows = append(rows, [2]string{"Rollback", status.Rollback})
	}
	rows = append(rows, [2]string{"Reboot required", strconv.FormatBool(status.RebootRequired)})
	_, err := fmt.Fprint(out, columns(rows))
	return err
}
