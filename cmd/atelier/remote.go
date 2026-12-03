package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/rpc"
)

// globalFlags are the root's persistent flags, which work before or after
// any subcommand.
type globalFlags struct {
	host    string
	timeout time.Duration
	json    bool
}

func (g *globalFlags) register(root *cobra.Command) {
	flags := root.PersistentFlags()
	flags.StringVarP(&g.host, "host", "H", "", "the server to talk to: local, unix:///path, a tailnet host such as ws1, or an https:// URL (default $"+client.HostEnv+", else local)")
	flags.DurationVar(&g.timeout, "timeout", 10*time.Second, "how long connecting and each call may take; 0 waits forever")
	flags.BoolVar(&g.json, "json", false, "print JSON, and errors as a JSON object on standard error")
}

// connect returns a client for the target -H/--host, or ATELIER_HOST,
// names.
func (g *globalFlags) connect() (*client.Client, error) {
	if g.timeout < 0 {
		return nil, usageError{fmt.Errorf("--timeout %s is negative; use 0 to wait forever", g.timeout)}
	}
	host := g.host
	if host == "" {
		host = os.Getenv(client.HostEnv)
	}
	target, err := client.Resolve(host)
	if err != nil {
		return nil, usageError{err}
	}
	return client.New(target), nil
}

// bounded is ctx limited by --timeout.
func (g *globalFlags) bounded(ctx context.Context) (context.Context, context.CancelFunc) {
	if g.timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, g.timeout)
}

// call makes one non-streaming call to the target, within --timeout.
func (g *globalFlags) call(cmd *cobra.Command, method string, params json.RawMessage) (json.RawMessage, error) {
	c, err := g.connect()
	if err != nil {
		return nil, err
	}
	defer c.Close()
	ctx, cancel := g.bounded(cmd.Context())
	defer cancel()
	return c.Call(ctx, method, params)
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
	{rpc.CodeNotSupported, 4, "The method exists, but its capability isn't live on that machine or over this connection."},
	{rpc.CodeRefused, 5, "Understood but not allowed, for example from this listener or caller. Don't retry as is."},
	{rpc.CodeTimeout, 6, "No answer within `--timeout`. The machine may be off or asleep; retry later or raise `--timeout`."},
	{rpc.CodeUnavailable, 7, "The server, or something it needs, can't be reached right now. Retrying later may work."},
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

// usageError is a mistake in the command line, reported as bad_request.
type usageError struct{ err error }

func (e usageError) Error() string { return e.err.Error() }
func (e usageError) Unwrap() error { return e.err }

// asRPCError gives any error the shape the API's errors have.
func asRPCError(err error) *rpc.Error {
	var rpcErr *rpc.Error
	var usage usageError
	switch {
	case errors.As(err, &rpcErr):
		return rpcErr
	case errors.As(err, &usage):
		return rpc.NewError(rpc.CodeBadRequest, usage.Error())
	default:
		return rpc.NewError(rpc.CodeInternal, err.Error())
	}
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
	e := asRPCError(err)
	stderr := cmd.ErrOrStderr()
	if g.json {
		data, _ := json.Marshal(struct {
			Error *rpc.Error `json:"error"`
		}{e})
		fmt.Fprintf(stderr, "%s\n", data)
	} else {
		fmt.Fprintf(stderr, "atelier: %s: %s\n", e.Data.Code, e.Message)
	}
	return exitError{exitCode(e.Data.Code)}
}

// apiErrors annotates the commands attach added, whose errors fail reports.
const apiErrors = "atelier.api_errors"

// attach adds cmds to root, so that each one's errors, and its subcommands',
// are reported once by fail: argument and flag errors as bad_request, and
// any other error with the exit code its error.data.code maps to. The other
// commands report errors as before. args are the command line's, which a
// flag error on root itself is reported for.
func (g *globalFlags) attach(root *cobra.Command, args []string, cmds ...*cobra.Command) {
	root.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		if cmd == root {
			// Cobra takes an unknown flag before the subcommand, as in
			// atelier --nope status, to be root's and the subcommand its
			// value; report it for the subcommand.
			cmd = subcommandIn(root, args)
		}
		if cmd.Annotations[apiErrors] == "" {
			return err
		}
		return g.fail(cmd, usageError{err})
	})
	for _, cmd := range cmds {
		g.wrap(cmd)
		root.AddCommand(cmd)
	}
}

// subcommandIn is the first of root's subcommands args name, or root.
func subcommandIn(root *cobra.Command, args []string) *cobra.Command {
	for _, arg := range args {
		for _, sub := range root.Commands() {
			if arg == sub.Name() || sub.HasAlias(arg) {
				return sub
			}
		}
	}
	return root
}

// wrap makes cmd's and its subcommands' errors go through fail.
func (g *globalFlags) wrap(cmd *cobra.Command) {
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	cmd.Annotations[apiErrors] = "true"
	if validate := cmd.Args; validate != nil {
		cmd.Args = func(cmd *cobra.Command, args []string) error {
			if err := validate(cmd, args); err != nil {
				return g.fail(cmd, usageError{err})
			}
			return nil
		}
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

// readParams reads api call's params: inline JSON, @file, - for standard
// input, or {} when there are none. They must be a JSON object.
func readParams(arg string, given bool, stdin io.Reader) (json.RawMessage, error) {
	var data []byte
	var err error
	source := "the params"
	switch {
	case !given:
		return json.RawMessage("{}"), nil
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
		return nil, usageError{fmt.Errorf("reading params: %w", err)}
	}
	data = bytes.TrimSpace(data)
	if !json.Valid(data) {
		return nil, usageError{fmt.Errorf("%s isn't valid JSON", source)}
	}
	if len(data) == 0 || data[0] != '{' {
		return nil, usageError{fmt.Errorf("%s must be a JSON object, such as {} or {\"method\": \"help.all\"}", source)}
	}
	return data, nil
}
