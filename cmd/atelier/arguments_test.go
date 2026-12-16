package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil"
)

// Exercise the shared command path with data types service.* doesn't use.
// This method and its command exist only in the test.
func TestMethodArguments(t *testing.T) {
	type params struct {
		Title   string   `json:"title"`
		Tools   []string `json:"tools,omitempty"`
		Offset  int      `json:"offset,omitempty"`
		Scale   float64  `json:"scale,omitempty"`
		Enabled bool     `json:"enabled,omitempty"`
		ID      string   `json:"id,omitempty"`
		Slot    int      `json:"slot,omitempty"`
	}
	ts := startServer(t)
	t.Setenv("ATELIER_SOCKET", ts.Socket)
	schema := rpc.SchemaFor[params]()
	schema.OneOf = []rpc.PropertyChoice{{Required: [1]string{"id"}}, {Required: [1]string{"slot"}}}
	var calls atomic.Int32
	method := rpc.Method{
		Spec:   rpc.Spec{Name: "fixture.echo", Summary: "Echo the request.", Safety: rpc.Mutating},
		Params: schema, Result: schema,
		Handler: func(_ context.Context, raw json.RawMessage) (any, error) {
			calls.Add(1)
			return raw, nil
		},
	}
	if err := ts.Registry().Add(method); err != nil {
		t.Fatal(err)
	}
	doc, _ := ts.Registry().Describe(t.Context(), method.Name)
	run := func(args ...string) (string, string, error) {
		t.Helper()
		root := &cobra.Command{Use: "test", SilenceUsage: true, SilenceErrors: true}
		var out, stderr bytes.Buffer
		g := &globalFlags{}
		g.register(root, args)
		cmd := methodCommand{Method: doc.MethodDefinition, Result: func(cmd *cobra.Command, _ map[string]any, raw json.RawMessage) error {
			return printJSON(cmd.OutOrStdout(), raw)
		}}.command(g)
		g.attach(root, cmd)
		root.SetOut(&out)
		root.SetErr(&stderr)
		root.SetArgs(append([]string{"echo", "--json"}, args...))
		err := root.Execute()
		return out.String(), stderr.String(), err
	}
	args := []string{"--title= a=b c ", "--id=001", "--offset=-2", "--scale=1.25", "--enabled=false", "--tools=001", "--tools=x=y", "--tools="}
	want := `{"title":" a=b c ","id":"001","offset":-2,"scale":1.25,"enabled":false,"tools":["001","x=y",""]}`
	post := peerPOST(t, "unix://"+ts.Socket, method.Name, want)
	if !post.valid() || post.Error != nil {
		t.Fatalf("RPC: %+v", post)
	}
	out, stderr, err := run(args...)
	if err != nil || stderr != "" {
		t.Fatalf("CLI: %s %v", stderr, err)
	}
	testutil.SameJSON(t, "params", []byte(out), string(post.Result))
	for _, bad := range [][]string{
		{"--title=both", "--id=001", "--slot=1"}, {"--title=neither"}, {"--id=1"},
		{"--title=a", "--slot=3.5"}, {"--title=a", "--id=1", "--scale=NaN"},
		{"--title=a", "--id=1", "--enabled=1"}, {"--title=a", "--id=1", "--enabled=True"},
	} {
		out, stderr, err := run(bad...)
		if err != (exitError{2}) || out != "" || !strings.Contains(stderr, "bad_request") {
			t.Errorf("%v: %s %s %v", bad, out, stderr, err)
		}
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("%d calls, want one per client", got)
	}
	help, _, _ := run("--help")
	for _, want := range []string{"--tools STRING...", "exactly one of", "title (string, required)"} {
		if !strings.Contains(help, want) {
			t.Errorf("missing %s in %s", want, help)
		}
	}
}
