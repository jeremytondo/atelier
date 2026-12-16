package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/fanout"
	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/host"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

func (g globalFlags) coordinator() *globalFlags {
	g.hosts, g.endpoints, g.member, g.target = nil, nil, nil, nil
	g.server, g.hostID = "", ""
	return &g
}

func coordinatorError(err error) error {
	e := rpc.AsError(err)
	return rpc.Errorf(e.Data.Code, "this selection needs the local Atelier coordinator. Check atelier server status and ATELIER_SOCKET. %s", e.Message)
}

func (g *globalFlags) inventory(cmd *cobra.Command, verbose bool) (fleet.Inventory, error) {
	var inv fleet.Inventory
	c := g.coordinator()
	// Inventory must not wait for live capability probes. A revision 9
	// coordinator can report its own identity without supporting host.list.
	var pong server.Pong
	if err := c.callInto(cmd, "server.ping", &pong); err != nil {
		return inv, coordinatorError(err)
	}
	if !pong.Pong {
		return inv, rpc.NewError(rpc.CodeUnavailable, "invalid server.ping response")
	}
	status := server.Status{APIRevision: pong.APIRevision, APIMinRevision: pong.APIMinRevision, HostID: pong.HostID}
	if err := c.validateRevision(status, "host.list"); err != nil {
		if pong.HostID != "" && (len(g.hosts) == 0 || len(g.hosts) == 1 && (g.hosts[0] == fleet.Self || g.hosts[0] == fleet.All)) {
			inv.Hosts = []fleet.Snapshot{{ListEntry: fleet.ListEntry{Host: "local", Self: true, HostID: pong.HostID, InstanceID: pong.InstanceID, Endpoint: "local", Status: fleet.Online, LastError: "Saved inventory unavailable. Upgrade Atelier on this machine."}, APIRevision: pong.APIRevision, APIMinRevision: pong.APIMinRevision, Compatibility: status.Compatibility()}}
		}
		return inv, err
	}
	raw, err := c.call(cmd, "host.list", fleet.ListParams{StatusParams: fleet.StatusParams{Hosts: g.hosts}, IncludeStatus: verbose})
	if err != nil {
		return inv, coordinatorError(err)
	}
	invalid := rpc.NewError(rpc.CodeRefused, "host.list returned an invalid or different selection")
	if json.Unmarshal(raw, &inv) != nil || len(inv.Hosts) == 0 {
		return inv, invalid
	}
	names := map[string]bool{}
	self := ""
	for _, s := range inv.Hosts {
		if s.Host == "" || names[s.Host] || s.Host == fleet.All || s.Host == fleet.Self {
			return inv, invalid
		}
		names[s.Host] = true
		if s.Self {
			if self != "" || s.Endpoint != "local" {
				return inv, invalid
			}
			self = s.Host
		}
	}
	if len(g.hosts) > 0 && g.hosts[0] != fleet.All {
		for _, name := range g.hosts {
			if name == fleet.Self {
				name = self
			}
			if !names[name] {
				return inv, invalid
			}
			delete(names, name)
		}
		if len(names) > 0 {
			return inv, invalid
		}
	}
	return inv, nil
}

func newHostsCmd(g *globalFlags) *cobra.Command {
	var verbose bool
	cmd := &cobra.Command{Use: "hosts [--verbose] [--json]", Annotations: map[string]string{rpcMethod: "host.list"}, Short: "List saved host information without waiting for live checks", Long: "Shows all known hosts by default, including this one. Repeat --host for a subset. An unreachable server may still be reachable from another host. Use status for a live check.", Example: "  atelier hosts --verbose --host mini --host ws1", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		inv, err := g.inventory(cmd, verbose)
		var incomplete error
		if err != nil {
			if len(inv.Hosts) != 1 || inv.Hosts[0].Compatibility == "compatible" || rpc.AsError(err).Data.Code != rpc.CodeNotSupported {
				return err
			}
			incomplete = exitError{exitCode(rpc.CodeNotSupported)}
		}
		if g.json {
			if err := printValue(cmd.OutOrStdout(), inv); err != nil {
				return err
			}
			return incomplete
		}
		slices.SortStableFunc(inv.Hosts, func(a, b fleet.Snapshot) int { return selfFirst(a.Self, b.Self) })
		w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
		fmt.Fprint(w, "HOST\tSTATUS\tLAST SEEN\tERROR")
		if verbose {
			fmt.Fprint(w, "\tHOST ID\tROLE\tPLATFORM\tAPI\tLAST EVENT")
		}
		fmt.Fprintln(w)
		for _, s := range inv.Hosts {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s", memberName(s.ListEntry, false), memberState(s.ListEntry), seen(s.LastSeen), terminalField(s.LastError))
			if s.Compatibility != "" && s.Compatibility != "compatible" {
				fmt.Fprintf(w, " API %d (%s). Upgrade Atelier on that machine", s.APIRevision, terminalField(s.Compatibility))
			}
			if verbose {
				var role, platform, event, api string
				if s.HostStatus != nil {
					role = s.HostStatus.Role
					platform = s.HostStatus.OS + "/" + s.HostStatus.Arch
				}
				if s.LastEvent != nil {
					event = s.LastEvent.Topic + " " + s.LastEvent.Time.Format(time.RFC3339)
				}
				if s.APIRevision != 0 {
					api = fmt.Sprint(s.APIRevision)
				}
				fmt.Fprintf(w, "\t%s\t%s\t%s\t%s\t%s", terminalField(s.HostID), terminalField(role), terminalField(platform), api, terminalField(event))
			}
			fmt.Fprintln(w)
		}
		if err := w.Flush(); err != nil {
			return err
		}
		if verbose {
			if err := printVersions(cmd.OutOrStdout(), inv.Hosts, false); err != nil {
				return err
			}
		}
		return incomplete
	}}
	cmd.Flags().BoolVar(&verbose, "verbose", false, "include last known details and timestamps")
	return cmd
}

func (g *globalFlags) targets(cmd *cobra.Command) ([]globalFlags, error) {
	if !g.multiple() {
		return []globalFlags{*g}, nil
	}
	inv, err := g.inventory(cmd, false)
	if err != nil {
		return nil, err
	}
	targets := make([]globalFlags, len(inv.Hosts))
	for i := range inv.Hosts {
		m := &inv.Hosts[i].ListEntry
		t := g.coordinator()
		t.hostID, t.member = m.HostID, m
		if !m.Self {
			t.server = m.Host
		} else if slices.Contains(g.hosts, m.Host) || g.hosts[0] == fleet.All && m.NodeID != "" {
			// Preserve a named local selection for the final discovery check.
			t.hosts = []string{m.Host}
		}
		targets[i] = *t
	}
	return targets, nil
}

func (g *globalFlags) label() string {
	if g.member != nil {
		return g.member.Host
	}
	return g.targetName()
}

func (g *globalFlags) ready() error {
	m := g.member
	if m == nil {
		return nil
	}
	switch {
	case m.Stale || m.Status == fleet.Ambiguous:
		return rpc.NewError(rpc.CodeRefused, "stale or ambiguous membership")
	case m.Status != fleet.Online:
		return rpc.NewError(rpc.CodeUnavailable, strings.TrimSpace(string(m.Status)+" "+m.LastError))
	case m.HostID == "" || !m.Self && (!strings.HasPrefix(m.Endpoint, "http://") && !strings.HasPrefix(m.Endpoint, "https://") && !strings.HasPrefix(m.Endpoint, "unix:///")):
		return rpc.NewError(rpc.CodeRefused, "missing identity or invalid peer endpoint")
	}
	return nil
}

// Live reads run independently. Buffer text per host so slow replies cannot
// interleave lines, and retain every result before setting the exit status.
func (g *globalFlags) live(cmd *cobra.Command, read func(*globalFlags, *cobra.Command) (any, error)) error {
	targets, err := g.targets(cmd)
	if err != nil {
		return err
	}
	var rows []map[string]any
	if g.json {
		rows = make([]map[string]any, len(targets))
	}
	problems := make([]*rpc.Error, len(targets))
	texts := make([]strings.Builder, len(targets))
	err = fanout.Each(cmd.Context(), 12, len(targets), func(ctx context.Context, i int) error {
		t := &targets[i]
		child := &cobra.Command{}
		child.SetContext(ctx)
		child.SetOut(&texts[i])
		var data any
		err := t.ready()
		if err == nil {
			data, err = read(t, child)
		}
		if err != nil {
			problems[i] = rpc.AsError(err)
		}
		if !g.json {
			return nil
		}
		row := map[string]any{}
		if data != nil {
			raw, err := json.Marshal(data)
			if err != nil {
				return err
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil {
				return err
			}
			for k, v := range fields {
				row[k] = v
			}
		}
		row["host"] = t.label()
		if problems[i] != nil {
			row["error"] = problems[i]
		}
		rows[i] = row
		return nil
	})
	if err != nil {
		return err
	}
	if g.json {
		if err := printValue(cmd.OutOrStdout(), map[string]any{"hosts": rows}); err != nil {
			return err
		}
	}
	code := 0
	for i, problem := range problems {
		if problem != nil && code == 0 {
			code = exitCode(problem.Data.Code)
		}
		if !g.json {
			if len(targets) > 1 || targets[i].member != nil {
				fmt.Fprintln(cmd.OutOrStdout(), terminalField(targets[i].label()))
			}
			fmt.Fprint(cmd.OutOrStdout(), texts[i].String())
			if problem != nil {
				fmt.Fprintf(cmd.OutOrStdout(), "%s  %s\n", problem.Data.Code, terminalField(problem.Message))
			}
		}
	}
	if code != 0 {
		return exitError{code}
	}
	return nil
}

func newStatusCmd(g *globalFlags) *cobra.Command {
	var verbose bool
	cmd := &cobra.Command{Use: "status [--verbose] [--json]", Annotations: map[string]string{rpcMethod: "server.status host.status"}, Short: "Check Atelier, API compatibility and connectivity live", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return g.live(cmd, func(t *globalFlags, c *cobra.Command) (any, error) {
			raw, err := t.call(c, "server.status", nil)
			if err != nil {
				return nil, err
			}
			var s server.Status
			if json.Unmarshal(raw, &s) != nil || s.APIRevision <= 0 {
				return nil, rpc.NewError(rpc.CodeUnavailable, "invalid server.status response")
			}
			if t.hostID != "" && s.HostID != t.hostID {
				return nil, rpc.NewError(rpc.CodeRefused, "selected host identity changed")
			}
			result := map[string]any{"server": raw, "compatibility": s.Compatibility()}
			rows := [][2]string{{"API revision", fmt.Sprintf("%d (minimum %d, %s)", s.APIRevision, s.APIMinRevision, s.Compatibility())}}
			if s.HostID == "" {
				result["access"] = "limited"
				rows = append(rows, [2]string{"Access", "limited. Check atelier " + terminalField(t.selector()) + " api list for permitted methods."})
			} else {
				t.hostID = s.HostID
				rows = append(rows, [2]string{"Atelier server", terminalField(s.AtelierVersion) + " (reachable)"})
				if verbose {
					if s.Commit != "" {
						rows = append(rows, [2]string{"Commit", terminalField(formatCommit(s.Commit, s.Dirty))})
					}
					rows = append(rows, [2]string{"Host ID", terminalField(s.HostID)}, [2]string{"Instance ID", terminalField(s.InstanceID)}, [2]string{"PID", fmt.Sprint(s.PID)}, [2]string{"Started", s.StartedAt.Format(time.RFC3339)}, [2]string{"Capabilities", terminalField(strings.Join(s.Capabilities, ", "))}, [2]string{"You", terminalField(describeCaller(s.You))})
					for _, l := range s.Listeners {
						rows = append(rows, [2]string{"Listener", terminalField(strings.TrimSpace(fmt.Sprintf("%s (%s) %s %s %s", l.Endpoint, l.Admission, strings.Join(l.Addresses, ", "), l.Problem, l.Warning)))})
					}
				}
				var h host.Status
				if s.Compatibility() == "compatible" {
					err = t.callInto(c, "host.status", &h)
					if err == nil && h.HostID != s.HostID {
						err = rpc.NewError(rpc.CodeRefused, "host identity changed during status")
					}
					if err == nil {
						result["host_status"] = h
						rows = append(rows, [2]string{"Machine", terminalField(h.Hostname + " " + h.Role + " " + h.OS + "/" + h.Arch)}, [2]string{"Tailscale", terminalField(h.Tailscale.State)})
					}
				}
			}
			if s.Compatibility() != "compatible" {
				err = rpc.NewError(rpc.CodeNotSupported, "incompatible API. Upgrade Atelier on that machine before making changes")
			}
			if !g.json {
				fmt.Fprint(c.OutOrStdout(), columns(rows))
			}
			return result, err
		})
	}}
	cmd.Flags().BoolVar(&verbose, "verbose", false, "include identity, process, listeners, capabilities and caller")
	return cmd
}
