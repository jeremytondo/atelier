package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

func newStatusCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "status [-H HOST] [--json]",
		Short: "Describe the server: versions, identity, capabilities and listeners",
		Long: `Calls server.status on the server -H names, this machine's by default.
--json prints the result as the API returns it.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			result, err := g.call(cmd, "server.status", nil)
			if err != nil {
				return err
			}
			if g.json {
				return printJSON(cmd.OutOrStdout(), result)
			}
			var s server.Status
			if err := json.Unmarshal(result, &s); err != nil {
				return rpc.Errorf(rpc.CodeInternal, "decoding server.status: %v", err)
			}
			rows := [][2]string{
				{"Atelier", s.AtelierVersion},
				{"API revision", fmt.Sprintf("%d (oldest supported %d)", s.APIRevision, s.APIMinRevision)},
				{"Host ID", s.HostID},
				{"Instance ID", s.InstanceID},
				{"PID", fmt.Sprint(s.PID)},
				{"Started", s.StartedAt.Format(time.RFC3339)},
				{"Capabilities", strings.Join(s.Capabilities, ", ")},
			}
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
	return &cobra.Command{
		Use:   "whoami [-H HOST] [--json]",
		Short: "Show which machine you're talking to, its role, and who you are",
		Long: `Calls server.whoami: the machine's hostname, host_id, role and capabilities,
and how the server admitted you. Run it first, to be sure you're on the
machine you meant.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			result, err := g.call(cmd, "server.whoami", nil)
			if err != nil {
				return err
			}
			if g.json {
				return printJSON(cmd.OutOrStdout(), result)
			}
			var w server.Whoami
			if err := json.Unmarshal(result, &w); err != nil {
				return rpc.Errorf(rpc.CodeInternal, "decoding server.whoami: %v", err)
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
		RunE: group,
	}
	cmd.AddCommand(newAPIListCmd(g), newAPIDescribeCmd(g), newAPICallCmd(g))
	return cmd
}

// group runs a command that only groups subcommands: it shows its help, and
// rejects an unknown subcommand rather than ignoring it.
func group(cmd *cobra.Command, args []string) error {
	if len(args) > 0 {
		return rpc.Errorf(rpc.CodeBadRequest, "unknown command %q for %q; see %s --help", args[0], cmd.CommandPath(), cmd.CommandPath())
	}
	return cmd.Help()
}

// methodSummary is one line of api list --json.
type methodSummary struct {
	Name       string     `json:"name"`
	Summary    string     `json:"summary"`
	Safety     rpc.Safety `json:"safety"`
	Capability string     `json:"capability,omitempty"`
	Available  bool       `json:"available"`
}

func newAPIListCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "list [--json]",
		Short: "List the methods the server offers",
		Long: `Lists every method help.all describes, with its safety tag. --json prints an
array of {name, summary, safety, capability, available}; for the full catalog
with schemas, run atelier api call help.all.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			result, err := g.call(cmd, "help.all", nil)
			if err != nil {
				return err
			}
			var catalog rpc.Catalog
			if err := json.Unmarshal(result, &catalog); err != nil {
				return rpc.Errorf(rpc.CodeInternal, "decoding help.all: %v", err)
			}
			methods := make([]methodSummary, 0, len(catalog.Methods))
			for _, m := range catalog.Methods {
				methods = append(methods, methodSummary{Name: m.Name, Summary: m.Summary, Safety: m.Safety, Capability: m.Capability, Available: m.Available})
			}
			if g.json {
				return printValue(cmd.OutOrStdout(), methods)
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "METHOD\tSAFETY\tSUMMARY")
			for _, m := range methods {
				summary := m.Summary
				if !m.Available {
					summary += fmt.Sprintf(" (needs %s, not available to this call)", m.Capability)
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\n", m.Name, m.Safety, summary)
			}
			return tw.Flush()
		},
	}
}

func newAPIDescribeCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "describe METHOD [--json]",
		Short: "Describe a method: its params and result schemas, notes and examples",
		Long:  `Calls help.method. --json prints the method's description as the API returns it.`,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			params, err := json.Marshal(rpc.HelpMethodParams{Method: args[0]})
			if err != nil {
				return err
			}
			result, err := g.call(cmd, "help.method", params)
			if err != nil {
				return err
			}
			if g.json {
				return printJSON(cmd.OutOrStdout(), result)
			}
			var doc rpc.MethodDoc
			if err := json.Unmarshal(result, &doc); err != nil {
				return rpc.Errorf(rpc.CodeInternal, "decoding help.method: %v", err)
			}
			_, err = io.WriteString(cmd.OutOrStdout(), rpc.RenderMethodMarkdown(doc))
			return err
		},
	}
}

func newAPICallCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "call METHOD [JSON | @FILE | -]",
		Short: "Call any method and print its result as JSON",
		Long: `Calls METHOD with params given inline as a JSON object, read from @FILE, or
read from standard input with -. Without params, it sends {}.

The result is printed as JSON: indented on a terminal, on one line when piped.
A failed call prints the error on standard error and exits with the code its
error.data.code maps to; see atelier skill show.`,
		Example: `  atelier api call server.ping
  atelier api call help.method '{"method": "host.status"}'
  atelier api call help.method @params.json
  echo '{"method": "host.status"}' | atelier api call help.method -`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			var arg string
			if len(args) == 2 {
				arg = args[1]
			}
			params, err := readParams(arg, len(args) == 2, cmd.InOrStdin())
			if err != nil {
				return err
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
		Use:   "events [--topic FILTER]... [--json]",
		Short: "Stream live events from the server until interrupted",
		Long: `Subscribes to events whose topics match the filters, all of them by default,
and prints each as it arrives until interrupted or the server closes the
stream. A filter is a topic such as host.changed, a prefix such as host.*, or *.

--json prints one JSON object per line (NDJSON), each flushed as it arrives:
{"subscription_id", "topic", "seq", "time", "data"}. seq counts from 1, so a
gap means events were missed.

--timeout bounds connecting and subscribing only. Interrupting exits 0; the
server closing the stream normally exits 0, and any other end exits 7
(unavailable).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			subCtx, cancel := g.bounded(ctx)
			defer cancel()
			c, err := g.connect(subCtx)
			if err != nil {
				return err
			}
			defer c.Close()
			stream, err := c.Subscribe(subCtx, topics)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
			defer stream.Close()
			out := cmd.OutOrStdout()
			if !g.json {
				fmt.Fprintf(cmd.ErrOrStderr(), "Streaming %s from %s. Press Ctrl-C to stop.\n", strings.Join(topics, ", "), c.Target().Endpoint)
			}
			for {
				ev, err := stream.Next(ctx)
				switch {
				case ctx.Err() != nil, errors.Is(err, io.EOF):
					return nil
				case err != nil:
					return err
				}
				if g.json {
					// Never indented: one event per line, written at once.
					line, err := json.Marshal(ev)
					if err != nil {
						return err
					}
					if _, err := out.Write(append(line, '\n')); err != nil {
						return err
					}
					continue
				}
				if _, err := fmt.Fprintf(out, "%s  %s  #%d  %s\n", ev.Time.Format(time.RFC3339), ev.Topic, ev.Seq, ev.Data); err != nil {
					return err
				}
			}
		},
	}
	cmd.Flags().StringSliceVar(&topics, "topic", []string{"*"}, "a topic `filter`: host.changed, host.*, or *; repeat it for more")
	return cmd
}
