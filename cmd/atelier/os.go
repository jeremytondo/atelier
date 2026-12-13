package main

import (
	"cmp"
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

// A reboot request should return promptly. If it hasn't, keep the job ID
// and report that the outcome is still unknown.
var rebootWait = 5 * time.Second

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
				return g.waitOS(cmd, name, raw)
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
			m.Detail += "\nThe server wait is at most 5s or --timeout if shorter. A still-running job exits 10."
		}
		if name != "os.status" {
			m.Detail += `

Waits for the job. --json prints the job as job wait does. With --direct,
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
	if g.json || method == "os.reboot" {
		wait := job.MaxWait
		bounded := *g
		if method == "os.reboot" {
			if bounded.timeout <= 0 || bounded.timeout > rebootWait {
				bounded.timeout = rebootWait
			}
			wait = bounded.timeout
		}
		result, final, err = bounded.checkedWait(cmd, s, wait)
		if err != nil {
			return g.lostOS(s.JobID, err)
		}
	} else {
		fmt.Fprintf(out, "Started %s as job %s on %s.\n", method, s.JobID, target)
		ended, err := g.streamLogs(cmd, s.JobID, out)
		if err != nil {
			return g.lostOS(s.JobID, err)
		}
		if ended == nil {
			return g.lostOS(s.JobID, rpc.NewError(rpc.CodeUnavailable, "stopped following the job"))
		}
		final = *ended
	}
	if final.JobID != s.JobID || final.Kind != method {
		return g.lostOS(s.JobID, rpc.NewError(rpc.CodeUnavailable, "the server returned a different job"))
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
		if err := printJSON(out, result); err != nil {
			return err
		}
	} else if final.State == job.Succeeded && len(final.Result) != 0 {
		var r osapi.Result
		if err := json.Unmarshal(final.Result, &r); err != nil {
			return rpc.Errorf(rpc.CodeInternal, "decoding %s result: %v", method, err)
		}
		if r.Rebooting {
			_, err := fmt.Fprintf(out, "Reboot requested on %s (job %s). Check what booted with atelier -S %s os status.\n", target, s.JobID, target)
			return err
		}
		fmt.Fprintln(out)
		return printOSStatus(out, r.Status)
	}
	return g.jobEnded(cmd, final, fmt.Sprintf("is still running. Check with atelier -S %s job wait job_id=%s", target, s.JobID))
}

func (g *globalFlags) lostOS(id string, err error) error {
	target := cmp.Or(g.server, "local")
	e := rpc.AsError(err)
	return g.osError(rpc.Errorf(e.Data.Code, "lost job %s on %s (%s). The outcome is unknown. Check atelier -S %s job wait job_id=%s or atelier -S %s os status after reconnecting", id, target, e.Message, target, id, target))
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
