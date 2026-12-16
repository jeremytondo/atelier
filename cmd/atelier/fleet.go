package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/serviceapi"
)

func newActivityCmd(g *globalFlags) *cobra.Command {
	def := fleet.CommandMethods()["host.activity"]
	return &cobra.Command{Use: "activity [--json]", Short: def.Summary, Example: "  atelier activity --host @all", Annotations: map[string]string{rpcMethod: def.Name + " rex.sessions t3.threads"}, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		var report fleet.Activity
		if g.multiple() {
			raw, err := g.coordinator().invoke(cmd, def, map[string]any{"hosts": g.hosts})
			if err != nil {
				return coordinatorError(err)
			}
			if json.Unmarshal(raw, &report) != nil || len(report.Hosts) == 0 {
				return rpc.NewError(rpc.CodeUnavailable, "invalid host.activity response")
			}
		} else {
			err := g.checkRevision(cmd, def.Name)
			entry := fleet.ListEntry{Host: g.label(), HostID: g.hostID, Status: fleet.Online, Self: g.server == "" || g.member != nil && g.member.Self}
			if err != nil {
				entry.Status = fleet.Unreachable
				entry.LastError = err.Error()
			}
			var readErr error
			report, readErr = fleet.DirectActivity(cmd.Context(), entry, func(ctx context.Context, _ fleet.ListEntry, method string, params, out any) fleet.Coverage {
				if err != nil {
					return fleet.Coverage{State: string(rpc.AsError(err).Data.Code)}
				}
				child := &cobra.Command{}
				child.SetContext(ctx)
				raw, e := g.call(child, method, params)
				if e != nil {
					return fleet.Coverage{State: string(rpc.AsError(e).Data.Code)}
				}
				if json.Unmarshal(raw, out) != nil {
					return fleet.Coverage{State: "invalid_reply"}
				}
				return fleet.Coverage{State: "ok"}
			})
			if readErr != nil {
				return readErr
			}
		}
		if err := g.fleetActivity(cmd, report); err != nil {
			return err
		}
		for _, p := range report.Hosts {
			if p.Rex.State != "ok" || p.T3.State != "ok" {
				return exitError{exitCode(rpc.CodeUnavailable)}
			}
		}
		return nil
	}}
}

// selfFirst orders the server's own machine, the member whose self is
// set, before its peers.
func selfFirst(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return -1
	}
	return 1
}

// memberName is a member's host, marked for the server's own machine:
// (this machine) when the server is this machine's, or (server) when it's
// another machine's, which remote reports.
func memberName(e fleet.ListEntry, remote bool) string {
	e.Host = terminalField(e.Host)
	switch {
	case !e.Self:
		return e.Host
	case remote:
		return e.Host + " (server)"
	}
	return e.Host + " (this machine)"
}

// remote reports whether the server the command asks is another machine's,
// over the tailnet, rather than this machine's, over a local socket.
func (g *globalFlags) remote() bool {
	if g.member != nil {
		return !g.member.Self
	}
	if len(g.hosts) == 1 && g.server != "" {
		return true
	}
	return !client.IsLocal(g.server) && !strings.HasPrefix(g.server, "unix://") && !strings.HasPrefix(g.server, "/")
}

// seen formats a last_seen time, or - if there's none.
func seen(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.Local().Format(time.RFC3339)
}

func drift(machines []fleet.Snapshot) map[string]map[string]bool {
	marked := map[string]map[string]bool{}
	for host, cs := range fleet.Compare(machines) {
		for _, c := range cs {
			if c.Verdict == "differs" || c.Verdict == "tie" {
				if marked[host] == nil {
					marked[host] = map[string]bool{}
				}
				marked[host][c.Part] = true
			}
		}
	}
	return marked
}

// printVersions prints each machine's versions, channels and needs, and
// marks what differs from the rest of the fleet.
func printVersions(w io.Writer, machines []fleet.Snapshot, remote bool) error {
	if len(machines) == 0 {
		return nil
	}
	marked := drift(machines)
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "HOST\tSERVER\tOS\tREX\tT3\tNEEDS")
	for _, s := range machines {
		parts := fleet.PartsOf(s)
		cells := []string{memberName(s.ListEntry, remote)}
		for _, part := range fleet.VersionParts {
			p := parts[part]
			cell := orDash(p.Version)
			if p.Channel != "" {
				cell += " (" + p.Channel + ")"
			}
			if marked[s.Host][part] {
				cell += " ≠"
			}
			cells = append(cells, terminalField(cell))
		}
		// An offline machine's needs are from when it was last seen, so
		// none are shown.
		var needs []string
		for _, sv := range s.Services {
			if s.Status != fleet.Online || s.Stale {
				break
			}
			for _, need := range serviceapi.Needs(sv.Versions, sv.Verdict) {
				needs = append(needs, string(sv.Name)+" "+need)
			}
		}
		cells = append(cells, terminalField(orDash(strings.Join(needs, ", "))))
		fmt.Fprintln(tw, strings.Join(cells, "\t"))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if len(marked) > 0 {
		_, err := fmt.Fprintln(w, "≠ differs from the rest of the fleet")
		return err
	}
	return nil
}

func memberState(p fleet.ListEntry) string {
	state := terminalField(string(p.Status))
	if p.Stale {
		state += " (discovery stale)"
	}
	if p.HostID == "" {
		state += " (identity unknown)"
	}
	return state
}

func (g *globalFlags) fleetActivity(cmd *cobra.Command, report fleet.Activity) error {
	if g.json {
		return printValue(cmd.OutOrStdout(), report)
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	for _, v := range report.Work {
		handoff := "session=" + v.Session + " block=" + v.Block
		if v.Source == "t3" {
			handoff = v.ThreadID + " " + v.Link
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%q\n", terminalField(v.Host), terminalField(v.Source), terminalField(v.State), terminalField(handoff), v.Title)
	}
	if len(report.Work) == 0 {
		answered, incomplete := false, false
		for _, m := range report.Hosts {
			for _, c := range []fleet.Coverage{m.Rex, m.T3} {
				answered = answered || c.State == "ok" || c.State == "truncated"
				incomplete = incomplete || c.State != "ok"
			}
		}
		switch {
		case !answered:
			fmt.Fprintln(w, "No activity sources answered. Check coverage below.")
		case incomplete:
			fmt.Fprintln(w, "Coverage is incomplete. No active work was reported by the sources that answered.")
		default:
			fmt.Fprintln(w, "No active work.")
		}
	}
	fmt.Fprintln(w, "HOST\tSTATUS\tREX\tT3")
	for _, p := range report.Hosts {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", terminalField(p.Host), memberState(p.ListEntry), terminalField(p.Rex.State), terminalField(p.T3.State))
	}
	return w.Flush()
}

func printFleetTools(w io.Writer, tools []fleet.Tool) {
	for _, t := range tools {
		fmt.Fprintf(w, "  %s\trequest %s\tinstalled %s\tallowed update %s\n", terminalField(t.Name), terminalField(t.Requested), terminalField(cmp.Or(t.Current, "missing")), terminalField(orDash(t.Allowed)))
	}
}
