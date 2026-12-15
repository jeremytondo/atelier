package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

const serverStatusMethod = "server.status"

func newStatusCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Annotations: map[string]string{rpcMethod: serverStatusMethod},
		Use:         "status [-S SERVER] [--json]",
		Short:       "Describe the server: versions, identity, capabilities and listeners",
		Long: `Calls server.status on the selected Atelier server.
--json prints the result as the API returns it.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, printed, err := callOrPrint[server.Status](g, cmd, serverStatusMethod, nil)
			if printed || err != nil {
				return err
			}
			revision := fmt.Sprintf("%d (oldest supported %d)", s.APIRevision, s.APIMinRevision)
			if s.HostID == "" && s.APIRevision > 0 {
				// The notification grant exposes only the revision range.
				hint := "Check api list on the same server for permitted methods."
				if target := g.targetName(); terminalField(target) == target {
					hint = fmt.Sprintf("Check atelier -S %s api list for permitted methods.", shellArg(target))
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "API revision  %s\nHost identity unavailable. %s\n", revision, hint)
				return err
			}
			rows := [][2]string{
				{"Atelier server", s.AtelierVersion},
			}
			if s.Commit != "" {
				rows = append(rows, [2]string{"Commit", formatCommit(s.Commit, s.Dirty)})
			}
			rows = append(rows,
				[2]string{"API revision", revision},
				[2]string{"Host ID", s.HostID},
				[2]string{"Instance ID", s.InstanceID},
				[2]string{"PID", fmt.Sprint(s.PID)},
				[2]string{"Started", s.StartedAt.Format(time.RFC3339)},
				[2]string{"Capabilities", strings.Join(s.Capabilities, ", ")},
			)
			for _, l := range s.Listeners {
				detail := string(l.Admission)
				if l.Primary {
					detail += ", primary"
				}
				rows = append(rows, [2]string{"Listener", fmt.Sprintf("%s (%s)", l.Endpoint, detail)})
			}
			rows = append(rows, [2]string{"You", describeCaller(s.You)})
			_, err = fmt.Fprint(cmd.OutOrStdout(), columns(rows))
			return err
		},
	}
}

func newWhoamiCmd(g *globalFlags) *cobra.Command {
	const method = "server.whoami"
	return &cobra.Command{
		Annotations: map[string]string{rpcMethod: method},
		Use:         "whoami [-S SERVER] [--json]",
		Short:       "Show which machine you're talking to, its role, and who you are",
		Long: `Calls server.whoami: the machine's hostname, host_id, role and capabilities,
and how the server admitted you. Run it first, to be sure you're on the
machine you meant.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			w, printed, err := callOrPrint[server.Whoami](g, cmd, method, nil)
			if printed || err != nil {
				return err
			}
			_, err = fmt.Fprint(cmd.OutOrStdout(), columns([][2]string{
				{"Host", w.Host},
				{"Host ID", w.HostID},
				{"Role", w.Role},
				{"Capabilities", strings.Join(w.Capabilities, ", ")},
				{"You", describeCaller(w.You)},
			}))
			return err
		},
	}
}

// describeCaller says who the server thinks the caller is.
func describeCaller(c server.Caller) string {
	var who string
	switch {
	case c.Login != "" && c.Name != "":
		who = fmt.Sprintf("%s (%s)", c.Login, c.Name)
	case c.Login != "":
		who = c.Login
	case c.UID != nil:
		who = fmt.Sprintf("uid %d", *c.UID)
	default:
		who = "unknown"
	}
	return fmt.Sprintf("%s over %s, admitted by %s", who, c.Transport, c.Admission)
}

func newAPICmd(g *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "api",
		Short: "Explore and call the server's API",
		Long: `The server describes its own API. list shows every method, describe shows one
method's params and result schemas and examples, and call calls any method.`,
		RunE: g.group,
	}
	cmd.AddCommand(newAPIListCmd(g), newAPIDescribeCmd(g), newAPICallCmd(g))
	return cmd
}

// group runs a command that only groups subcommands: it shows its help, and
// rejects an unknown subcommand, and --json, rather than ignoring them.
func (g *globalFlags) group(cmd *cobra.Command, args []string) error {
	if len(args) > 0 {
		return rpc.Errorf(rpc.CodeBadRequest, "unknown command %q for %q; see %s --help", args[0], cmd.CommandPath(), cmd.CommandPath())
	}
	if err := g.refuseJSON(cmd, "without a subcommand prints its help"); err != nil {
		return err
	}
	return cmd.Help()
}

func newAPIListCmd(g *globalFlags) *cobra.Command {
	const method = "help.all"
	return &cobra.Command{
		Annotations: map[string]string{rpcMethod: method},
		Use:         "list [--json]",
		Short:       "List the methods the server offers",
		Long: `Lists the methods from help.all and whether you can dispatch them over
POST /rpc. Use atelier events for subscriptions. --json returns help.all
with methods (including schemas and examples) and error_codes.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			catalog, printed, err := callOrPrint[rpc.Catalog](g, cmd, method, nil)
			if printed || err != nil {
				return err
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "METHOD\tSAFETY\tACCESS\tTRANSPORTS\tCAPABILITY\tPOST /rpc\tSUMMARY")
			for _, m := range catalog.Methods {
				status := m.UnavailableReason
				switch {
				case m.Access == "" && m.Available:
					status = "unknown (older server)"
				case m.Available:
					status = "available"
				case status == "":
					status = "unavailable"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", m.Name, m.Safety, m.Access,
					strings.Join(m.Transports, ","), m.Capability, status, m.Summary)
			}
			return tw.Flush()
		},
	}
}

func newAPIDescribeCmd(g *globalFlags) *cobra.Command {
	const method = "help.method"
	return &cobra.Command{
		Annotations: map[string]string{rpcMethod: method},
		Use:         "describe METHOD [--json]",
		Short:       "Describe a method: its params and result schemas, notes and examples",
		Long: `Calls help.method for POST /rpc. Availability covers dispatch only. Runtime
permissions may still be needed. --json prints the full API description.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			doc, printed, err := callOrPrint[rpc.MethodDoc](g, cmd, method, rpc.HelpMethodParams{Method: args[0]})
			if printed || err != nil {
				return err
			}
			_, err = io.WriteString(cmd.OutOrStdout(), rpc.RenderMethodMarkdown(doc))
			return err
		},
	}
}

func newAPICallCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Annotations: map[string]string{rpcTransport: "post"},
		Use:         "call METHOD [JSON | @FILE | -] [--json]",
		Short:       "Call any method and print its result as JSON",
		Long: `Calls METHOD with params given inline as a JSON object, read from @FILE, or
read from standard input with -. Without params, it sends {}.

The result is printed as JSON: indented on a terminal, on one line when piped.
A failed call prints the error on standard error and exits with the code its
error.data.code maps to. See atelier -S local skill show.`,
		Example: `  atelier api call server.ping
  atelier api call help.method '{"method": "host.status"}'
  atelier api call help.method @params.json
  echo '{"method": "host.status"}' | atelier api call help.method -`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			params, err := readParams(args[1:], cmd.InOrStdin())
			if err != nil {
				return err
			}
			if job.StartsChange(args[0]) || args[0] == "fleet.call" {
				if err := g.checkRevision(cmd, args[0]); err != nil {
					return err
				}
			}
			result, err := g.call(cmd, args[0], params)
			if err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), result)
		},
	}
}

func newEventsCmd(g *globalFlags) *cobra.Command {
	var topics []string
	cmd := &cobra.Command{
		Annotations: map[string]string{rpcMethod: client.SubscribeMethod},
		Use:         "events [--topic FILTER]... [--json]",
		Short:       "Stream live events from the server until interrupted",
		Long: `Subscribes to events whose topics match the filters, all of them by default,
and prints each as it arrives until interrupted or the server closes the
stream. A filter is a topic such as job.event, a prefix such as fleet.*, or *.

--json prints one JSON object per line (NDJSON), each flushed as it arrives:
{"subscription_id", "topic", "seq", "time", "data"}. seq counts from 1, so a
gap means events were missed.

--timeout bounds connecting and subscribing only. Interrupting exits 0; the
server closing the stream normally exits 0, and any other end exits 7
(unavailable).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			var start func(context.Context, *client.Client) (bool, error)
			if !g.json {
				start = func(_ context.Context, c *client.Client) (bool, error) {
					fmt.Fprintf(cmd.ErrOrStderr(), "Streaming %s from %s. Press Ctrl-C to stop.\n", strings.Join(topics, ", "), c.Target().Endpoint)
					return false, nil
				}
			}
			err := g.follow(cmd, topics, start, func(ev rpc.Event) (bool, error) {
				if g.json {
					return false, writeLine(out, ev)
				}
				_, err := fmt.Fprintf(out, "%s  %s  #%d  %s\n", ev.Time.Format(time.RFC3339), ev.Topic, ev.Seq, ev.Data)
				return false, err
			})
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		},
	}
	cmd.Flags().StringSliceVar(&topics, "topic", []string{"*"}, "a topic `filter`: job.event, fleet.*, or *; repeat it for more")
	return cmd
}
