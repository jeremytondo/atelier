package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptrace"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
)

// globalFlags are the root's persistent flags, which work before or after
// any subcommand.
type globalFlags struct {
	server       string // original selector for follow-up instructions
	hosts        []string
	endpoints    []string
	member       *fleet.ListEntry
	hostID       string
	expectReboot bool
	target       *client.Target // resolve once for discovery, dispatch and any follow-up
	timeout      time.Duration
	json         bool
}

// defaultTimeout is the default value of --request-timeout.
const defaultTimeout = 10 * time.Second

func (g *globalFlags) register(root *cobra.Command, args []string) {
	root.PersistentPreRunE = g.selectServer
	flags := root.PersistentFlags()
	flags.StringArrayVar(&g.hosts, "host", nil, "host name, @self or @all (repeat for a subset)")
	flags.StringArrayVar(&g.endpoints, "endpoint", nil, "exact socket path, address or URL for one server")
	root.RegisterFlagCompletionFunc("host", func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
		return []string{"@self", "@all"}, cobra.ShellCompDirectiveNoFileComp
	})
	flags.DurationVar(&g.timeout, "request-timeout", defaultTimeout, "how long connecting and each call may take; 0 waits forever")
	flags.BoolVar(&g.json, "json", false, "print JSON, and errors as a JSON object on standard error")
	root.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		g.json = jsonOnFlagError(cmd, args)
		if strings.Contains(err.Error(), "--timeout") && cmd.CommandPath() != "atelier job wait" {
			err = errors.New("use --request-timeout for the global request limit. --timeout is only for job wait")
		}
		if strings.Contains(err.Error(), "--bump") && cmd.CommandPath() == "atelier tools update" {
			err = errors.New("--bump was removed. Edit the global mise request separately, then run atelier tools update")
		}
		if strings.Contains(err.Error(), "--server") || strings.Contains(err.Error(), "'S'") {
			err = errors.New("-S and --server are obsolete. Use --host NAME or --endpoint ADDRESS")
		}
		return g.fail(cmd, usage(err))
	})
}

// Cobra can mistake a subcommand for an unknown flag's value and select
// top-level setup for --nope skill setup. If the command path recovered
// from the root differs, use its flags for the whole line, including flags
// that precede the subcommand.
func jsonOnFlagError(cmd *cobra.Command, args []string) bool {
	enabled, found := scanJSONFlags(cmd, args)
	if found != cmd {
		enabled, _ = scanJSONFlags(found, args)
	}
	return enabled
}

// scanJSONFlags finds the last valid --json setting and follows positional
// arguments from the root. ParseAll uses the command's flag definitions
// without setting their values. Feed it one token at a time so a malformed
// flag doesn't hide later flags, and skip any required value, even "--".
func scanJSONFlags(cmd *cobra.Command, args []string) (bool, *cobra.Command) {
	flags := pflag.NewFlagSet(cmd.Name(), pflag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.AddFlagSet(cmd.LocalFlags())
	flags.AddFlagSet(cmd.InheritedFlags())
	var enabled bool
	visit := func(flag *pflag.Flag, value string) error {
		if flag.Name == "json" {
			if v, err := strconv.ParseBool(value); err == nil {
				enabled = v
			}
		}
		return nil
	}
	found := cmd.Root()
	for i := 0; i < len(args) && args[i] != "--"; i++ {
		err := flags.ParseAll(args[i:i+1], visit)
		if _, needsValue := err.(*pflag.ValueRequiredError); needsValue {
			i++
		}
		if flags.NArg() > 0 && found.HasSubCommands() {
			found, _, _ = found.Find(flags.Args())
		}
	}
	return enabled, found
}

// localOnly names the commands that always act on this machine, including
// all their subcommands. The generated reference uses the same list.
var localOnly = []string{"setup", "server", "doctor", "skill", "mac quit", "mac restart"}

// selectServer runs after flag parsing and before any command can act,
// including commands such as os that can bypass the server entirely.
func (g *globalFlags) selectServer(cmd *cobra.Command, _ []string) error {
	top := cmd
	for top.HasParent() && top.Parent().HasParent() {
		top = top.Parent()
	}

	switch top.Name() {
	case "atelier", "help", "completion", cobra.ShellCompRequestCmd, cobra.ShellCompNoDescRequestCmd:
		return nil
	}
	bad := func(msg string) error { return g.fail(cmd, rpc.NewError(rpc.CodeBadRequest, msg)) }
	if g.timeout < 0 {
		return bad("--request-timeout cannot be negative")
	}
	// Revision 9 launch agents can start the new binary before their
	// bundled (--log) or standalone (--socket) plist has been refreshed.
	legacyHost, present := os.LookupEnv("ATELIER_HOST")
	legacyLaunch := cmd.CommandPath() == "atelier server run" && present && legacyHost == "" &&
		os.Getenv(client.ServerEnv) == "local" && (cmd.Flags().Changed("log") || cmd.Flags().Changed("socket"))
	for _, env := range []string{client.ServerEnv, "ATELIER_HOST"} {
		if legacyLaunch && env == client.ServerEnv {
			continue
		}
		if os.Getenv(env) != "" {
			return bad(env + " is obsolete. Unset it and use --host NAME or --endpoint ADDRESS")
		}
	}
	if err := fleet.ValidateNames(g.hosts); err != nil {
		return g.fail(cmd, err)
	}
	path := strings.TrimPrefix(cmd.CommandPath(), "atelier ")
	if path == "job recover" && (len(g.endpoints) != 0 || len(g.hosts) != 0 && g.hosts[0] != fleet.Self) {
		return bad("job recover requires the original local coordinator. Run it there or set ATELIER_SOCKET to its local socket")
	}
	if len(g.endpoints) > 0 {
		if len(g.endpoints) != 1 || len(g.hosts) > 0 || strings.TrimSpace(g.endpoints[0]) == "" {
			return bad("use one nonempty --endpoint without --host")
		}
		if path == "hosts" || path == "tools compare" {
			return bad(path + " needs the local coordinator. Use --host or set ATELIER_SOCKET")
		}
		g.server = g.endpoints[0]
	}
	if g.multiple() {
		switch path {
		case "hosts", "status", "activity", "version", "update", "service list", "tools compare", "tools status", "tools update":
		default:
			return bad(path + " requires a single host")
		}
	} else if len(g.hosts) == 1 && g.hosts[0] != fleet.Self && path != "hosts" {
		g.server = g.hosts[0]
	}
	if g.server != "" && slices.ContainsFunc(localOnly, func(name string) bool { return path == name || strings.HasPrefix(path, name+" ") }) {
		return bad(cmd.CommandPath() + " works on this machine only. Drop --host or --endpoint")
	}
	return nil
}

func (g *globalFlags) multiple() bool {
	return len(g.hosts) > 1 || len(g.hosts) == 1 && g.hosts[0] == fleet.All
}

var directHost = fleet.Direct

// Resolve once and pin the destination through discovery, dispatch and waits.
func (g *globalFlags) connect(ctx context.Context) (*client.Client, error) {
	if g.timeout < 0 {
		return nil, rpc.NewError(rpc.CodeBadRequest, "--request-timeout cannot be negative")
	}
	if g.target == nil {
		if g.member == nil && len(g.hosts) == 1 && g.server != "" {
			m, err := directHost(ctx, g.server)
			if err != nil {
				return nil, err
			}
			g.member = &m
		}
		var t client.Target
		var err error
		switch {
		case g.member != nil && !g.member.Self:
			t, err = client.Endpoint(ctx, g.member.Endpoint)
			if t.Socket == "" {
				t.NodeID = g.member.NodeID
			}
		case len(g.endpoints) > 0:
			t, err = client.Endpoint(ctx, g.server)
		case g.member != nil || g.server == "":
			t, err = client.Resolve(ctx, "")
		default:
			t, err = client.Resolve(ctx, g.server)
		}
		if err != nil {
			return nil, err
		}
		g.target = &t
	}
	target := *g.target
	target.HostID = g.hostID
	return client.New(target), nil
}

func (g *globalFlags) selector() string {
	if len(g.endpoints) != 0 {
		return "--endpoint " + shellArg(g.server)
	}
	if g.server == "" {
		return "--host @self"
	}
	return "--host " + shellArg(g.server)
}

// refuseJSON is the bad_request for --json on cmd, which prints only plain
// text, as why says, so --json never quietly prints something else; nil
// without --json. Every command whose output isn't JSON calls it.
func (g *globalFlags) refuseJSON(cmd *cobra.Command, why string) error {
	if !g.json {
		return nil
	}
	return rpc.Errorf(rpc.CodeBadRequest, "%s %s; --json doesn't apply", cmd.CommandPath(), why)
}

// plainText makes cmd, whose output is plain text, as why says, refuse
// --json before it runs, reporting it through fail. It's for commands
// that can't call refuseJSON themselves, or mustn't start at all.
func (g *globalFlags) plainText(cmd *cobra.Command, why string) {
	cmd.PreRunE = func(cmd *cobra.Command, _ []string) error {
		if err := g.refuseJSON(cmd, why); err != nil {
			return g.fail(cmd, err)
		}
		return nil
	}
}

// bounded is ctx limited by --request-timeout.
func (g *globalFlags) bounded(ctx context.Context) (context.Context, context.CancelFunc) {
	if g.timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, g.timeout)
}

// call makes one non-streaming call to the target, within --request-timeout.
// params marshal to a JSON object, or are nil for {}.
func (g *globalFlags) call(cmd *cobra.Command, method string, params any) (json.RawMessage, error) {
	return g.callWithin(cmd, 0, method, params)
}

// callOrPrint calls method with params, as call does. With --json it prints
// the result and reports printed; otherwise it decodes the result as T.
func callOrPrint[T any](g *globalFlags, cmd *cobra.Command, method string, params any) (v T, printed bool, err error) {
	result, err := g.call(cmd, method, params)
	if err != nil {
		return v, false, err
	}
	if g.json {
		return v, true, printJSON(cmd.OutOrStdout(), result)
	}
	if err := json.Unmarshal(result, &v); err != nil {
		return v, false, rpc.Errorf(rpc.CodeInternal, "decoding %s: %v", method, err)
	}
	return v, false, nil
}

// encodeParams marshals params, nil meaning none.
func encodeParams(params any) (json.RawMessage, error) {
	if params == nil {
		return nil, nil
	}
	if raw, ok := params.(json.RawMessage); ok {
		return raw, nil
	}
	data, err := json.Marshal(params)
	if err != nil {
		return nil, rpc.Errorf(rpc.CodeBadRequest, "encoding the params: %v", err)
	}
	return data, nil
}

// callWithin makes one non-streaming call to the target that may take extra
// longer than --request-timeout, as job.wait does by design. Resolving the target
// and connecting to it, including TLS, still must take at most --request-timeout;
// the whole call, at most --request-timeout plus extra.
func (g *globalFlags) callWithin(cmd *cobra.Command, extra time.Duration, method string, params any) (json.RawMessage, error) {
	raw, err := encodeParams(params)
	if err != nil {
		return nil, err
	}
	connectCtx, cancelConnect := g.bounded(cmd.Context())
	defer cancelConnect()
	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()
	if g.timeout > 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, g.timeout+extra)
		defer stop()
	}
	c, err := g.connect(connectCtx)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	// Recheck the name after discovery. Keep the original connection address
	// even when Tailscale now advertises another one for the same node.
	if m := g.member; m != nil && (len(g.hosts) == 1 || !m.Self && m.NodeID != "" && m.DNSName != "") && (job.StartsChange(method) || rpc.ChangesState(method)) {
		current, err := directHost(connectCtx, m.Host)
		if err != nil || m.NodeID == "" || current.Host != m.Host || current.NodeID != m.NodeID || current.DNSName != m.DNSName || current.Self != m.Self {
			return nil, rpc.NewError(rpc.CodeRefused, "host membership changed before dispatch. Check the selected name and host ID")
		}
	}
	// If --request-timeout passes before the call has a connection, give up.
	var connected atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }})
	defer context.AfterFunc(connectCtx, func() {
		if !connected.Load() {
			cancel()
		}
	})()
	result, err := c.Call(ctx, method, raw)
	if err != nil && !connected.Load() && errors.Is(connectCtx.Err(), context.DeadlineExceeded) {
		return nil, &client.ConnectionError{Err: rpc.Errorf(rpc.CodeTimeout, "%s didn't answer in time", c.Target().Endpoint)}
	}
	var lost *client.LostReply
	uncertain := errors.As(err, &lost)
	if method == "host.call" {
		var call fleet.CallParams
		if json.Unmarshal(raw, &call) == nil && len(call.Hosts) == 1 && job.StartsChange(call.Method) {
			if err == nil && !job.ValidAcceptance(result, call.Method, "") {
				err = rpc.NewError(rpc.CodeUnavailable, "invalid acceptance reply")
				uncertain = true
			}
			if uncertain {
				// At this hop the only known server identity is the relay's.
				return nil, fleet.UnknownAcceptance(call.Hosts[0], call.Method, "", err)
			}
		}
	} else if job.StartsChange(method) {
		if uncertain {
			return nil, g.unknownAcceptance(method, err)
		}
		if err == nil && !job.ValidAcceptance(result, method, g.hostID) {
			return nil, g.unknownAcceptance(method, rpc.NewError(rpc.CodeUnavailable, "invalid acceptance reply"))
		}
	}
	return result, err
}

func (g *globalFlags) targetName() string { return cmp.Or(g.server, "local") }

func (g *globalFlags) unknownAcceptance(method string, err error) *rpc.Error {
	cause := rpc.AsError(err)
	target, check := g.targetName(), job.StateCheck(method)
	hint := "Check job list and " + check + " on the original server using the original selector."
	if terminalField(target) == target {
		hint = fmt.Sprintf("Check atelier %s job list and atelier %s %s.", g.selector(), g.selector(), check)
	}
	e := rpc.Errorf(cause.Data.Code, "%s acceptance unknown on %s. The change may have started. %s Similar jobs or missing history cannot establish whether this request ran. Do not repeat it automatically. %s", method, target, hint, cause.Message)
	e.Data.Acceptance, e.Data.Target, e.Data.HostID, e.Data.StateCheck = "unknown", target, g.hostID, check
	return e
}

// follow streams the events on topics. It connects and subscribes within
// --request-timeout, then runs start, if not nil, within what's left of it, then
// hands each event to each, until start or each reports done or fails, the
// server ends the stream, which returns io.EOF, or the command is
// interrupted, which returns nil.
func (g *globalFlags) follow(cmd *cobra.Command, topics []string, start func(context.Context, *client.Client) (done bool, err error), each func(rpc.Event) (done bool, err error)) error {
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// interrupted drops the error an interrupt causes.
	interrupted := func(err error) error {
		if ctx.Err() == context.Canceled {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	setupCtx, cancel := g.bounded(ctx)
	defer cancel()
	c, err := g.connect(setupCtx)
	if err != nil {
		return interrupted(err)
	}
	defer c.Close()
	stream, err := c.Subscribe(setupCtx, topics)
	if err != nil {
		return interrupted(err)
	}
	defer stream.Close()
	if start != nil {
		if done, err := start(setupCtx, c); done || err != nil {
			return interrupted(err)
		}
	}
	cancel()
	for {
		ev, err := stream.Next(ctx)
		if err != nil {
			return interrupted(err)
		}
		if done, err := each(ev); done || err != nil {
			return err
		}
	}
}

// writeLine writes v as one line of JSON, never indented, at once: a line
// of NDJSON.
func writeLine(w io.Writer, v any) error {
	line, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(line, '\n'))
	return err
}

// Exit codes, by error.data.code. An error without one of these codes exits
// 1. The agent guide's table is generated from this list.
var exitCodes = []struct {
	code   rpc.ErrorCode
	exit   int
	advice string
}{
	{rpc.CodeBadRequest, 2, "Fix the command or params; `error.data.field` names the bad param. Check `atelier api describe <method>`."},
	{rpc.CodeNotFound, 3, "The method, or what it was asked about, doesn't exist. Check `atelier api list`."},
	{rpc.CodeNotSupported, 4, "Check the API revision, transport and capabilities on that machine."},
	{rpc.CodeRefused, 5, "Understood but not allowed, for example from this listener or caller. Don't retry as is."},
	{rpc.CodeTimeout, 6, "No answer within `--request-timeout`. Before retrying a change, check whether it took effect."},
	{rpc.CodeUnavailable, 7, "The server or a dependency was unreachable, or the reply was invalid. Before retrying a change, check whether it took effect."},
}

// jobExits are the exit statuses job wait and job logs -f end with, by the
// job's state. The agent guide's table is generated from this list.
var jobExits = []struct {
	state  job.State
	exit   int
	advice string
}{
	{job.Succeeded, 0, "The job succeeded; `result` holds what it did."},
	{job.Failed, 8, "The job failed; `error.code` and `error.message` say why, and `atelier job logs <job_id>` shows its output."},
	{job.Canceled, 9, "The job stopped after a cancellation request. Inspect any partial result."},
	{job.Running, 10, "Still running when the wait ended. Use `job wait` with the same `job_id` on the same server."},
	{job.Unknown, 11, "The server could not verify the outcome. Inspect the same host before any further change."},
}

// jobExit is the exit status for a job that's in state.
func jobExit(state job.State) int {
	for _, e := range jobExits {
		if e.state == state {
			return e.exit
		}
	}
	return 1
}

// exitCode is the exit status for an error with code.
func exitCode(code rpc.ErrorCode) int {
	for _, c := range exitCodes {
		if c.code == code {
			return c.exit
		}
	}
	return 1
}

// usage reports a mistake in the command line, such as Cobra's argument
// and flag errors, as bad_request.
func usage(err error) *rpc.Error {
	return rpc.NewError(rpc.CodeBadRequest, err.Error())
}

// fail reports err once, on standard error, and returns the exit its code
// maps to. With --json the report is a single-line JSON object,
// {"error": {"code": ..., "message": ..., "data": {"code": ..., "field": ...}}},
// so standard output only ever carries results.
func (g *globalFlags) fail(cmd *cobra.Command, err error) error {
	var exit exitError
	if errors.As(err, &exit) {
		return err
	}
	e := rpc.AsError(err)
	stderr := cmd.ErrOrStderr()
	if g.json {
		data, _ := json.Marshal(struct {
			Error *rpc.Error `json:"error"`
		}{e})
		fmt.Fprintf(stderr, "%s\n", data)
	} else {
		fmt.Fprintf(stderr, "atelier: %s: %s\n", terminalField(string(e.Data.Code)), terminalField(e.Message))
	}
	return exitError{exitCode(e.Data.Code)}
}

// apiErrors marks commands added by attach, whose errors fail reports.
const apiErrors = "atelier.api_errors"

// attach adds cmds to root and reports their errors through fail.
func (g *globalFlags) attach(root *cobra.Command, cmds ...*cobra.Command) {
	for _, cmd := range cmds {
		g.wrap(cmd)
		root.AddCommand(cmd)
	}
}

// usageArgs reports positional argument errors even for setup, which handles
// its own runtime errors.
func (g *globalFlags) usageArgs(validate cobra.PositionalArgs) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if err := validate(cmd, args); err != nil {
			return g.fail(cmd, usage(err))
		}
		return nil
	}
}

// wrap makes cmd's and its subcommands' errors go through fail.
func (g *globalFlags) wrap(cmd *cobra.Command) {
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	cmd.Annotations[apiErrors] = "true"
	if cmd.Args != nil {
		cmd.Args = g.usageArgs(cmd.Args)
	}
	if run := cmd.RunE; run != nil {
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			if err := run(cmd, args); err != nil {
				return g.fail(cmd, err)
			}
			return nil
		}
	}
	for _, sub := range cmd.Commands() {
		g.wrap(sub)
	}
}

// outputIsTerminal reports whether JSON output goes to a terminal, where
// it's indented. Tests replace it.
var outputIsTerminal = isTerminal

// printJSON prints a JSON value: indented on a terminal, on one line
// otherwise, so piped output is one line per value.
func printJSON(w io.Writer, data []byte) error {
	var buf bytes.Buffer
	var err error
	if outputIsTerminal(w) {
		err = json.Indent(&buf, data, "", "  ")
	} else {
		err = json.Compact(&buf, data)
	}
	if err != nil {
		return rpc.Errorf(rpc.CodeInternal, "the server sent invalid JSON: %v", err)
	}
	buf.WriteByte('\n')
	_, err = w.Write(buf.Bytes())
	return err
}

// printValue marshals v and prints it as printJSON does.
func printValue(w io.Writer, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return printJSON(w, data)
}

// readParams reads a command's params from args, its last optional
// argument: inline JSON, @file, - for standard input, or {} when args is
// empty. They must be a JSON object.
func readParams(args []string, stdin io.Reader) (json.RawMessage, error) {
	if len(args) == 0 {
		return json.RawMessage("{}"), nil
	}
	arg := args[0]
	var data []byte
	var err error
	source := "the params"
	switch {
	case arg == "-":
		source = "standard input"
		data, err = io.ReadAll(stdin)
	case strings.HasPrefix(arg, "@"):
		source = arg[1:]
		data, err = os.ReadFile(arg[1:])
	default:
		data = []byte(arg)
	}
	if err != nil {
		return nil, rpc.Errorf(rpc.CodeBadRequest, "reading params: %v", err)
	}
	data = bytes.TrimSpace(data)
	if !json.Valid(data) {
		return nil, rpc.Errorf(rpc.CodeBadRequest, "%s isn't valid JSON", source)
	}
	if len(data) == 0 || data[0] != '{' {
		return nil, rpc.Errorf(rpc.CodeBadRequest, "%s must be a JSON object, such as {} or {\"method\": \"help.all\"}", source)
	}
	return data, nil
}
