package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/op"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

// methodCommand opts one registry method into the CLI. Keep the wire values
// until dispatch so explicit false, zero and empty strings survive omitempty.
type methodCommand struct {
	Method      rpc.MethodDefinition
	MinRevision int // Defaults to revision 5 (caller-aware discovery).
	Missing     func(*cobra.Command, string) error
	Detail      string
	Example     string
	// StreamLogs handles the op instead of Result, reserving follow for -f.
	StreamLogs bool
	Validate   func(map[string]any) error
	Result     func(*cobra.Command, map[string]any, json.RawMessage) error
	// Dispatch chooses between a checked RPC and explicit offline recovery
	// after validation. It receives the encoded params, not a result.
	Dispatch func(*cobra.Command, map[string]any, json.RawMessage) error
}

func (m methodCommand) command(g *globalFlags) *cobra.Command {
	def := m.Method
	use, help := m.arguments()
	var follow bool
	if m.StreamLogs {
		use += " [-f]"
	}
	cmd := &cobra.Command{
		Use:               use + " [--json]",
		Short:             def.Summary,
		Long:              strings.TrimSpace(def.Summary + "\n\nCalls " + def.Name + ". " + m.Detail + help),
		Example:           m.Example,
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
			if m.Validate != nil {
				if err := m.Validate(params); err != nil {
					return err
				}
			}
			if m.Dispatch != nil {
				return m.Dispatch(cmd, params, data)
			}
			raw, err := g.callMethod(cmd, m, params, data)
			if err != nil {
				return err
			}
			if m.StreamLogs {
				return g.streamResult(cmd, def.Name, raw, follow)
			}
			return m.Result(cmd, params, raw)
		},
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
	minimum := max(5, m.MinRevision)
	var status server.Status
	if err := g.callInto(cmd, "server.status", &status); err != nil {
		return err
	}
	if status.APIRevision < minimum || status.APIMinRevision > server.APIRevision ||
		status.APIMinRevision < 1 || status.APIMinRevision > status.APIRevision {
		return rpc.Errorf(rpc.CodeNotSupported, "%s requires compatible API revisions (CLI %d–%d, server %d–%d). Update the older build", def.Name, minimum, server.APIRevision, status.APIMinRevision, status.APIRevision)
	}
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
			return rpc.Errorf(rpc.CodeRefused, "%s is local only. Run it on the selected machine with -S local", def.Name)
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
	// A running op omits its terminal result. If the CLI relies on a
	// typed result at completion, the server must advertise it now.
	if result := def.Result.Properties["result"]; def.Result.Properties["op_id"] != nil && result != nil && result.Type != "" && live.Result.Properties["result"] == nil {
		return incompatible("missing op result schema")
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

func startedOp(method string, raw json.RawMessage) (op.Snapshot, error) {
	s, err := decodeSnapshot(method, raw)
	if err != nil || s.OpID == "" || s.Kind != method {
		return op.Snapshot{}, rpc.Errorf(rpc.CodeUnavailable, "invalid op from %s. Check op list on the same server before retrying", method)
	}
	return s, nil
}

// waitResult prints the complete op.wait reply for automation and hands
// successful results to the human formatter. Preserve op wait's exit codes.
func (g *globalFlags) waitResult(cmd *cobra.Command, start op.Snapshot, wait time.Duration, show func(json.RawMessage) error) error {
	raw, s, err := g.checkedWait(cmd, start, wait)
	if err != nil {
		return err
	}
	if g.json {
		if err := printJSON(cmd.OutOrStdout(), raw); err != nil {
			return err
		}
	} else if s.State == op.Succeeded {
		return show(s.Result)
	}
	return g.opEnded(cmd, s, fmt.Sprintf("is still running after %s", wait))
}

// streamResult follows a log op and stops a requested follow on interruption.
func (g *globalFlags) streamResult(cmd *cobra.Command, method string, raw json.RawMessage, follow bool) error {
	s, err := startedOp(method, raw)
	if err != nil {
		return err
	}
	ended, err := g.followLogs(cmd, s.OpID)
	if follow && !ended {
		// Interrupted, or failed: stop following on the server too.
		g.cancelOp(cmd, s.OpID)
	}
	return err
}

// cancelOp asks the server to cancel op id, for up to cancelWait, even once
// the command's context has ended, and ignores how that goes.
func (g *globalFlags) cancelOp(cmd *cobra.Command, id string) {
	const cancelWait = 5 * time.Second
	ctx, cancel := context.WithTimeout(context.WithoutCancel(cmd.Context()), cancelWait)
	defer cancel()
	c, err := g.connect(ctx)
	if err != nil {
		return
	}
	defer c.Close()
	params, _ := json.Marshal(op.CancelParams{OpID: id})
	c.Call(ctx, "op.cancel", params)
}
