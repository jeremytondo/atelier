package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/serviceapi"
)

func newFleetCmd(g *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "fleet",
		Short: "See and call the fleet: this machine and the tailnet's other Atelier servers",
		Long: `The server's fleet is its own machine and its peers: the other Atelier
servers on the tailnet that its owner owns. It keeps a live snapshot of each
member. list shows the members and whether the server is connected to them,
status shows their cached snapshots, and call runs any method on one of
them. The server's own machine comes first, marked (this machine), or
(server) when -S names another machine's server.

These commands use the selected server's view of the fleet. To call a peer
directly, use atelier -S <peer> api call.`,
		RunE: g.group,
	}
	methods := fleet.CommandMethods()
	cmd.AddCommand(methodCommand{Method: methods["fleet.activity"], Detail: "Check coverage for each source below the work. Open link in T3 or explicitly call rex.focus on the named host with session and block. This read never changes focus.", Example: "  atelier fleet activity hosts=ws1 hosts=mini", Result: g.fleetActivity}.command(g))
	cmd.AddCommand(g.fleetListCmd(methods["fleet.list"]), g.fleetStatusCmd(methods["fleet.status"]), newFleetCallCmd(g))
	return cmd
}

func (g *globalFlags) fleetListCmd(def rpc.MethodDefinition) *cobra.Command {
	return methodCommand{Method: def, Detail: "Read from memory. Repeat hosts= for a subset. Offline means asleep. Unreachable means the server did not answer. Stale discovery cannot prove membership.", Example: "  atelier fleet list hosts=mini hosts=ws1 --json",
		Result: func(cmd *cobra.Command, _ map[string]any, raw json.RawMessage) error {
			if g.json {
				return printJSON(cmd.OutOrStdout(), raw)
			}
			var list fleet.List
			if err := json.Unmarshal(raw, &list); err != nil {
				return err
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "HOST\tSTATUS\tLAST SEEN\tENDPOINT\tERROR")
			slices.SortStableFunc(list.Peers, func(a, b fleet.ListEntry) int { return selfFirst(a.Self, b.Self) })
			for _, p := range list.Peers {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", memberName(p, g.remote()), memberState(p), seen(p.LastSeen), p.Endpoint, p.LastError)
			}
			return tw.Flush()
		}}.command(g)
}

func (g *globalFlags) fleetStatusCmd(def rpc.MethodDefinition) *cobra.Command {
	return methodCommand{Method: def, Detail: "Read from memory. Repeat hosts= for a subset. Offline means asleep. Unreachable means the server did not answer. Stale discovery cannot prove membership.", Example: "  atelier fleet status hosts=mini hosts=ws1 --json",
		Result: func(cmd *cobra.Command, _ map[string]any, raw json.RawMessage) error {
			if g.json {
				return printJSON(cmd.OutOrStdout(), raw)
			}
			var st fleet.Status
			if err := json.Unmarshal(raw, &st); err != nil {
				return err
			}
			machines := st.Peers
			slices.SortStableFunc(machines, func(a, b fleet.Snapshot) int { return selfFirst(a.Self, b.Self) })
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "HOST\tSTATUS\tROLE\tOS\tSERVER\tAPI\tLAST SEEN\tLAST EVENT")
			for _, s := range machines {
				role, osName := "", ""
				if s.HostStatus != nil {
					role, osName = s.HostStatus.Role, s.HostStatus.OS+"/"+s.HostStatus.Arch
				}
				api, event := "", ""
				if s.APIRevision > 0 {
					api = fmt.Sprint(s.APIRevision)
				}
				if s.LastEvent != nil {
					event = s.LastEvent.Topic
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", memberName(s.ListEntry, g.remote()), memberState(s.ListEntry), role, osName, s.AtelierVersion, api, seen(s.LastSeen), event)
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			return printVersions(cmd.OutOrStdout(), machines, g.remote())
		}}.command(g)
}

func newFleetCallCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "call HOST METHOD [JSON | @FILE | -] [--json]",
		Short: "Call any method on a member of the fleet, through the server",
		Long: `Calls fleet.call, which forwards METHOD to HOST with params given inline as a
JSON object, read from @FILE, or read from standard input with -. Without
params, it sends {}. For the server's own machine, the server runs METHOD
itself, so every member fleet list shows is called the same way.

The member's result is printed as JSON, as atelier api call prints it, and
its errors exit with the code their error.data.code maps to. Only a local
server forwards: over Tailscale, fleet.call is refused.`,
		Example: `  atelier fleet call ws1 host.status
  atelier fleet call ws1 os.update '{"reboot": false}'
  atelier fleet call ws1 job.wait '{"job_id": "job_01J...", "timeout": "15m"}' --timeout 16m`,
		Args: cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			params, err := readParams(args[2:], cmd.InOrStdin())
			if err != nil {
				return err
			}
			if err := g.checkRevision(cmd, "fleet.call"); err != nil {
				return err
			}
			result, err := g.call(cmd, "fleet.call", fleet.CallParams{Host: args[0], Method: args[1], Params: params})
			if err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), result)
		},
	}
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
	return !client.IsLocal(g.server) && !strings.HasPrefix(g.server, "unix://")
}

// seen formats a last_seen time, or - if there's none.
func seen(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.Local().Format(time.RFC3339)
}

// The parts of a machine whose versions fleet status shows, in order.
var versionParts = []string{"core", "os", "rex", "t3"}

// part is one part's version on a machine, as it reports it.
type part struct {
	// version is the one shown: the running one, else the one installed.
	version, channel string
	// running is the one that's running, which drift compares: an
	// installed version is in another form than a running one for Rex
	// (1.0.2.3099+<commit> against 1.0.2-snapshot.3099), and isn't what the
	// machine runs.
	running string
}

// partsOf are a machine's parts, from its snapshot: the core's version and
// the OS image's from server.status and host.status, and every service's
// channel, and Rex's and T3's versions, from service.list. Nothing is
// worked out but which version to show: the running one, else the one
// installed.
func partsOf(s fleet.Snapshot) map[string]part {
	parts := map[string]part{"core": {version: s.AtelierVersion, running: s.AtelierVersion}}
	if s.HostStatus != nil {
		parts["os"] = part{version: s.HostStatus.OSImageVersion, running: s.HostStatus.OSImageVersion}
	}
	for _, sv := range s.Services {
		v := sv.Versions
		channel := v.Channel
		if channel == serviceapi.ChannelUnknown {
			channel = ""
		}
		switch sv.Name {
		case serviceapi.Atelier:
			parts["core"] = part{version: s.AtelierVersion, running: s.AtelierVersion, channel: channel}
		case serviceapi.Rex, serviceapi.T3:
			version := cmp.Or(v.Running, v.Installed)
			if version == "" && sv.Verdict != nil {
				version = sv.Verdict.Version
			}
			parts[string(sv.Name)] = part{version: version, running: v.Running, channel: channel}
		}
	}
	return parts
}

// drift finds, for each part, the machines whose running version or
// channel differs from the rest's: from the one most of them share, or from
// each other when no one is shared by most. Only online machines count, and
// only what runs: a stopped service's installed version, and unknowns, are
// left out.
func drift(machines []fleet.Snapshot) map[string]map[string]bool {
	marked := map[string]map[string]bool{}
	for _, name := range versionParts {
		versions, channels := map[string]string{}, map[string]string{}
		for _, s := range machines {
			if s.Status != fleet.Online || s.Stale {
				continue
			}
			p := partsOf(s)[name]
			switch {
			case p.running == "":
			case name == "core":
				// core/v0.5.0, v0.5.0 and 0.5.0 are one release.
				versions[s.Host] = serviceapi.CoreVersion(p.running)
			default:
				versions[s.Host] = strings.TrimPrefix(p.running, "v")
			}
			if p.channel != "" {
				channels[s.Host] = p.channel
			}
		}
		for _, values := range []map[string]string{versions, channels} {
			for host := range outliers(values) {
				if marked[host] == nil {
					marked[host] = map[string]bool{}
				}
				marked[host][name] = true
			}
		}
	}
	return marked
}

// outliers are the keys whose value isn't the one most share; every key,
// when no value is shared by more than any other and they differ.
func outliers(values map[string]string) map[string]bool {
	counts := map[string]int{}
	for _, v := range values {
		counts[v]++
	}
	if len(counts) < 2 {
		return nil
	}
	mode, top, tied := "", 0, false
	for v, n := range counts {
		switch {
		case n > top:
			mode, top, tied = v, n, false
		case n == top:
			tied = true
		}
	}
	out := map[string]bool{}
	for k, v := range values {
		if tied || v != mode {
			out[k] = true
		}
	}
	return out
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
		parts := partsOf(s)
		cells := []string{memberName(s.ListEntry, remote)}
		for _, part := range versionParts {
			p := parts[part]
			cell := orDash(p.version)
			if p.channel != "" {
				cell += " (" + p.channel + ")"
			}
			if marked[s.Host][part] {
				cell += " ≠"
			}
			cells = append(cells, cell)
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
		cells = append(cells, orDash(strings.Join(needs, ", ")))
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
	state := string(p.Status)
	if p.Stale {
		state += " (discovery stale)"
	}
	if p.HostID == "" {
		state += " (identity unknown)"
	}
	return state
}

func (g *globalFlags) fleetActivity(cmd *cobra.Command, _ map[string]any, raw json.RawMessage) error {
	if g.json {
		return printJSON(cmd.OutOrStdout(), raw)
	}
	var report fleet.Activity
	if err := json.Unmarshal(raw, &report); err != nil {
		return err
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	for _, v := range report.Work {
		handoff := "session=" + v.Session + " block=" + v.Block
		if v.Source == "t3" {
			handoff = v.ThreadID + " " + v.Link
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%q\n", v.Host, v.Source, v.State, handoff, v.Title)
	}
	if len(report.Work) == 0 {
		fmt.Fprintln(w, "No active work in the returned results.")
	}
	fmt.Fprintln(w, "HOST\tSTATUS\tREX\tT3")
	for _, p := range report.Peers {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", p.Host, memberState(p.ListEntry), p.Rex.State, p.T3.State)
	}
	return w.Flush()
}
