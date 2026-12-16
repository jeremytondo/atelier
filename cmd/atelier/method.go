package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

// methodCommand opts one registry method into the CLI. Keep the wire values
// until dispatch so explicit false, zero and empty strings survive omitempty.
type methodCommand struct {
	Method rpc.MethodDefinition

	Missing func(*cobra.Command, string) error
	Detail  string
	Example string
	// StreamLogs handles the job instead of Result, reserving follow for -f.
	StreamLogs bool
	Validate   func(map[string]any) error
	Result     func(*cobra.Command, map[string]any, json.RawMessage) error
	// Dispatch chooses between a checked RPC and explicit offline recovery
	// after validation. It receives the encoded params, not a result.
	Dispatch func(*cobra.Command, map[string]any, json.RawMessage) error
}

// Commands declare the methods they expose (space-separated), or the
// transport for a generic call. The first method supplies the CLI arguments.
// Some wire parameters are private to the coordinator or use a flag.
const (
	rpcMethod    = "rpc-method"
	rpcTransport = "rpc-transport"
	rpcArguments = "rpc-arguments"
)

func (m methodCommand) command(g *globalFlags) *cobra.Command {
	def := m.Method
	use, help := m.arguments()
	if def.Access == "local_only" {
		m.Detail = "Local only. Use the selected machine's socket (--host @self on that machine). " + m.Detail
	}
	var follow bool
	if job.StartsChange(def.Name) {
		use += " [--no-wait]"
	}
	if m.StreamLogs {
		use += " [-f]"
	}
	cmd := &cobra.Command{
		Use:               use + " [--json]",
		Short:             def.Summary,
		Long:              strings.TrimSpace(def.Summary + "\n\nCalls " + def.Name + ". " + m.Detail + help),
		Example:           m.Example,
		Annotations:       map[string]string{rpcMethod: def.Name, rpcArguments: strings.Join(m.keys(), " ")},
		Args:              cobra.ArbitraryArgs,
		ValidArgsFunction: m.complete,
		RunE: func(cmd *cobra.Command, args []string) error {
			params, err := m.parse(args, follow)
			if err != nil {
				return err
			}
			data, err := encodeParams(params)
			if err != nil {
				return err
			}
			if err := def.Params.ValidateParams(data); err != nil {
				return err
			}
			if id, ok := params["job_id"].(string); ok {
				if err := job.ValidateID(id); err != nil {
					return err
				}
			}
			if m.Validate != nil {
				if err := m.Validate(params); err != nil {
					return err
				}
			}
			if job.StartsChange(def.Name) || def.Name == "job.wait" {
				ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
				defer stop()
				cmd.SetContext(ctx)
			}
			if m.Dispatch != nil {
				return m.Dispatch(cmd, params, data)
			}
			raw, err := g.callMethod(cmd, m, params, data)
			if err != nil {
				return err
			}
			if noWait(cmd) {
				return g.accepted(cmd, raw)
			}
			if m.StreamLogs {
				return g.streamResult(cmd, def.Name, raw, follow)
			}
			return m.Result(cmd, params, raw)
		},
	}
	if job.StartsChange(def.Name) {
		cmd.Flags().Bool("no-wait", false, "return the accepted job immediately, before completion")
	}
	if m.StreamLogs {
		// pflag requires a long name. An empty name is unreachable
		// (-- ends flag parsing). Document -f in Use and Detail,
		// leaving the shared completion description empty for --.
		cmd.Flags().BoolVarP(&follow, "", "f", false, "")
		cmd.Flags().Lookup("").Hidden = !g.completingShort
	}
	return cmd
}

func (g *globalFlags) callMethod(cmd *cobra.Command, m methodCommand, params map[string]any, data json.RawMessage) (json.RawMessage, error) {
	if err := g.checkMethod(cmd, m, params, data); err != nil {
		return nil, err
	}
	return g.call(cmd, m.Method.Name, data)
}

// checkMethod checks the selected server over the same transport as the
// action. Availability is advisory. Dispatch enforces policy again.
func (g *globalFlags) checkMethod(cmd *cobra.Command, m methodCommand, params map[string]any, data json.RawMessage) error {
	def := m.Method
	if err := g.checkRevision(cmd, def.Name); err != nil {
		return err
	}
	return g.checkLiveMethod(cmd, m, params, data)
}

func (g *globalFlags) checkLiveMethod(cmd *cobra.Command, m methodCommand, params map[string]any, data json.RawMessage) error {
	def := m.Method
	raw, err := g.call(cmd, "help.method", rpc.HelpMethodParams{Method: def.Name})
	if err != nil && m.Missing != nil && rpc.AsError(err).Data.Code == rpc.CodeNotFound {
		return m.Missing(cmd, def.Name)
	}
	if err != nil {
		return err
	}
	var live rpc.MethodDoc
	if json.Unmarshal(raw, &live) != nil || live.Name != def.Name {
		return rpc.Errorf(rpc.CodeUnavailable, "invalid help.method response for %s", def.Name)
	}
	if !live.Available || live.UnavailableReason != "" {
		switch live.UnavailableReason {
		case "local_only":
			return rpc.Errorf(rpc.CodeRefused, "%s is local only. Run it on the selected machine with --host @self", def.Name)
		case "incompatible_revision":
			return rpc.Errorf(rpc.CodeNotSupported, "%s requires a compatible API revision. %s", def.Name, rpc.RevisionNote)
		case "websocket_required":
			return rpc.Errorf(rpc.CodeNotSupported, "%s requires a WebSocket", def.Name)
		default:
			return rpc.Errorf(rpc.CodeNotSupported, "%s is unavailable on this server (capability %q). Check atelier status on the same target", def.Name, live.Capability)
		}
	}
	incompatible := func(detail string) error {
		return rpc.Errorf(rpc.CodeNotSupported, "%s has an incompatible schema on this server (%s). Check atelier api describe %s on the same target and update the CLI or server", def.Name, detail, def.Name)
	}
	if def.Access == "local_only" && live.Access != def.Access {
		return incompatible("the server does not enforce local access")
	}
	if live.Safety != def.Safety || !slices.Contains(live.Transports, "post") {
		return incompatible("safety or transport changed")
	}
	if live.Params == nil || live.Params.Type != "object" || live.Params.AdditionalProperties != false {
		return incompatible("expected a closed params object")
	}
	for key := range params {
		if !acceptsType(live.Params.Properties[key], def.Params.Properties[key]) {
			return incompatible("missing or changed parameter " + key)
		}
	}
	if err := live.Params.ValidateParams(data); err != nil {
		return incompatible(err.Message)
	}
	if !acceptsType(def.Result, live.Result) {
		return incompatible("changed result type or required fields")
	}
	// A running job omits its terminal result. If the CLI relies on a
	// typed result at completion, the server must advertise it now.
	if result := def.Result.Properties["result"]; def.Result.Properties["job_id"] != nil && result != nil && result.Type != "" && live.Result.Properties["result"] == nil {
		return incompatible("missing job result schema")
	}
	return nil
}

// The server receives parameters and the CLI receives results. The sender
// must provide required fields and cannot introduce null where the receiver
// expects a concrete value. Extra result fields and updated prose are fine.
func acceptsType(want, got *rpc.Schema) bool {
	if want == nil || got == nil || want.Type != got.Type || (got.Nullable && !want.Nullable) {
		return false
	}
	if want.Type == "array" {
		return acceptsType(want.Items, got.Items)
	}
	for key, field := range want.Properties {
		required := slices.Contains(want.Required, key)
		if required && !slices.Contains(got.Required, key) {
			return false
		}
		if actual, ok := got.Properties[key]; (ok || required) && !acceptsType(field, actual) {
			return false
		}
	}
	return true
}

func startedJob(method string, raw json.RawMessage) (job.Snapshot, error) {
	s, err := decodeSnapshot(method, raw)
	if err != nil || s.JobID == "" || s.Kind != method {
		return job.Snapshot{}, rpc.Errorf(rpc.CodeUnavailable, "invalid job from %s. Check job list on the same server before retrying", method)
	}
	return s, nil
}

// waitResult prints the complete job.wait reply for automation and hands
// successful results to the human formatter. Preserve job wait's exit codes.
func (g *globalFlags) waitResult(cmd *cobra.Command, start job.Snapshot, wait time.Duration, show func(json.RawMessage) error) error {
	raw, s, err := g.checkedWait(cmd, start, wait)
	if err != nil {
		return err
	}
	if g.json {
		if err := g.printWait(cmd, raw, s); err != nil {
			return err
		}
	} else if s.State == job.Succeeded {
		return show(s.Result)
	} else if len(s.Result) > 0 {
		if err := g.printJob(cmd.OutOrStdout(), s); err != nil {
			return err
		}
	}
	return g.jobEnded(cmd, s, fmt.Sprintf("is still running after %s", wait))
}

// streamResult follows a log job and stops a requested follow on interruption.
func (g *globalFlags) streamResult(cmd *cobra.Command, method string, raw json.RawMessage, follow bool) error {
	s, err := startedJob(method, raw)
	if err != nil {
		return err
	}
	ended, err := g.followLogs(cmd, s.JobID, serviceLogs)
	if follow && !ended {
		// Interrupted, or failed: stop following on the server too.
		g.cancelJob(cmd, s.JobID)
	}
	return err
}

// cancelJob asks the server to cancel job id, for up to cancelWait, even once
// the command's context has ended, and ignores how that goes.
func (g *globalFlags) cancelJob(cmd *cobra.Command, id string) {
	const cancelWait = 5 * time.Second
	ctx, cancel := context.WithTimeout(context.WithoutCancel(cmd.Context()), cancelWait)
	defer cancel()
	c, err := g.connect(ctx)
	if err != nil {
		return
	}
	defer c.Close()
	raw, err := c.Call(ctx, "server.status", nil)
	var st server.Status
	if err != nil || json.Unmarshal(raw, &st) != nil || st.HostID != g.hostID || st.Compatibility() != "compatible" {
		return
	}
	params, _ := json.Marshal(job.CancelParams{JobID: id})
	c.Call(ctx, "job.cancel", params)
}

func (g *globalFlags) checkRevision(cmd *cobra.Command, method string) error {
	var status server.Status
	if method == "host.list" || method == "fleet.list" || method == "fleet.status" {
		// These reads must stay independent of live capability probes.
		var pong server.Pong
		if err := g.callInto(cmd, "server.ping", &pong); err != nil {
			return err
		}
		if !pong.Pong {
			return rpc.NewError(rpc.CodeUnavailable, "invalid server.ping response")
		}
		status.APIRevision, status.APIMinRevision = pong.APIRevision, pong.APIMinRevision
	} else if err := g.callInto(cmd, "server.status", &status); err != nil {
		return err
	}
	if g.hostID != "" && status.HostID != g.hostID {
		return rpc.NewError(rpc.CodeRefused, "missing or different host identity. Check the selected server")
	}
	if status.HostID != "" {
		g.hostID = status.HostID
	}
	if status.Compatibility() != "compatible" {
		advice := "Update the older build"
		if status.APIRevision > 0 && status.APIRevision < server.APIMinRevision {
			advice += ". On the server machine, confirm all active work has finished before running atelier --host @self server restart. Verify with atelier --host @self status --json"
		}
		return rpc.Errorf(rpc.CodeNotSupported, "%s requires compatible API revisions (CLI %d–%d, server %d–%d). %s", method, server.APIMinRevision, server.APIRevision, status.APIMinRevision, status.APIRevision, advice)
	}
	if job.StartsChange(method) || strings.HasPrefix(method, "job.") || method == "service.logs" {
		if status.HostID == "" || g.hostID != "" && g.hostID != status.HostID {
			return rpc.NewError(rpc.CodeRefused, "missing or different host identity. Check the selected server")
		}
		g.hostID = status.HostID
	}
	return nil
}

func noWait(cmd *cobra.Command) bool {
	skip, _ := cmd.Flags().GetBool("no-wait")
	return skip
}

func (g *globalFlags) accepted(cmd *cobra.Command, raw json.RawMessage) error {
	if g.json {
		return printJSON(cmd.OutOrStdout(), raw)
	}
	var s job.Snapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		return err
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "Accepted %s as job %s on %s (host_id=%s). %s\n", terminalField(s.Kind), terminalField(s.JobID), terminalField(g.targetName()), terminalField(s.HostID), g.waitHint(s))
	return err
}
