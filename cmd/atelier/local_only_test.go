package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/command"
	"github.com/jeremytondo/atelier/internal/integrations/bootc"
	"github.com/jeremytondo/atelier/internal/service"
)

// TestMain clears $ATELIER_HOST, which a developer's shell may export, so
// tests that run local-only commands aren't refused for it. Tests that
// need it set it themselves. And atelier os never runs sudo or bootc on
// this machine, which may run Atelier OS: tests that run it here give it a
// fake (localOS).
func TestMain(m *testing.M) {
	os.Unsetenv(client.HostEnv)
	localBootc = func(command.Streams) bootc.Bootc { return bootc.Bootc{Runner: refuseBootc{}} }
	os.Exit(m.Run())
}

// localOnlyPaths is the path of every local-only command and its
// subcommands, such as ["server", "status"].
func localOnlyPaths(t *testing.T) [][]string {
	t.Helper()
	root := newRootCmd(nil)
	var paths [][]string
	var walk func(cmd *cobra.Command, path []string)
	walk = func(cmd *cobra.Command, path []string) {
		paths = append(paths, path)
		for _, sub := range cmd.Commands() {
			walk(sub, append(slices.Clone(path), sub.Name()))
		}
	}
	for _, name := range localOnly {
		cmd, _, err := root.Find([]string{name})
		if err != nil || cmd == root {
			t.Fatalf("localOnly names %q, which isn't a command", name)
		}
		walk(cmd, []string{name})
	}
	return paths
}

// runStubbed runs args as run does, but with every command's own work
// replaced by one that records it ran, so a command that isn't refused
// changes nothing on this machine.
func runStubbed(t *testing.T, args []string) (ran bool, stdout, stderr string, code int) {
	t.Helper()
	root := newRootCmd(args)
	var stub func(cmd *cobra.Command)
	stub = func(cmd *cobra.Command) {
		cmd.RunE = func(*cobra.Command, []string) error {
			ran = true
			return nil
		}
		for _, sub := range cmd.Commands() {
			stub(sub)
		}
	}
	for _, sub := range root.Commands() {
		stub(sub)
	}
	var out, errOut strings.Builder
	root.SetIn(strings.NewReader(""))
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(args)
	err := root.ExecuteContext(context.Background())
	var exit exitError
	switch {
	case err == nil:
	case errors.As(err, &exit):
		code = exit.code
	default:
		t.Fatalf("atelier %s: unreported error %v", strings.Join(args, " "), err)
	}
	return ran, out.String(), errOut.String(), code
}

// hostRefusal is the message a local-only command fails with when given a
// -H/--host other than local.
func hostRefusal(cmdPath string) string {
	return cmdPath + " works on this machine only; drop -H/--host or pass -H local"
}

// envRefusal is the message a local-only command fails with when
// $ATELIER_HOST is env, which isn't local, and -H/--host isn't given.
func envRefusal(cmdPath, env string) string {
	return fmt.Sprintf("%s works on this machine only, but $ATELIER_HOST is %q; pass -H local to run it here, or unset ATELIER_HOST", cmdPath, env)
}

// checkRefused checks that atelier args was refused with bad_request,
// exit 2, before it ran, with message want on stderr, as one line of JSON
// when args has --json, and nothing on stdout.
func checkRefused(t *testing.T, args []string, ran bool, stdout, stderr string, code int, want string) {
	t.Helper()
	if ran {
		t.Errorf("atelier %s ran", strings.Join(args, " "))
	}
	if code != 2 {
		t.Errorf("exit %d, want 2", code)
	}
	if stdout != "" {
		t.Errorf("printed %q on stdout, want nothing", stdout)
	}
	if !slices.Contains(args, "--json") {
		if stderr != "atelier: bad_request: "+want+"\n" {
			t.Errorf("stderr %q, want the bad_request %q", stderr, want)
		}
		return
	}
	var got struct {
		Error struct {
			Message string `json:"message"`
			Data    struct {
				Code string `json:"code"`
			} `json:"data"`
		} `json:"error"`
	}
	oneLine(t, stderr, &got)
	if got.Error.Message != want || got.Error.Data.Code != "bad_request" {
		t.Errorf("stderr %q, want the bad_request %q", stderr, want)
	}
}

// TestLocalOnlyRefusesHost: every local-only command and subcommand fails
// with bad_request, before doing anything, when given a -H/--host other
// than local, wherever it's given and whatever $ATELIER_HOST is.
func TestLocalOnlyRefusesHost(t *testing.T) {
	for _, env := range []string{"", "ws1"} {
		t.Setenv(client.HostEnv, env)
		for _, path := range localOnlyPaths(t) {
			for name, args := range map[string][]string{
				"before":      append([]string{"-H", "ws1"}, path...),
				"after":       append(slices.Clone(path), "-H", "ws1"),
				"unix":        append(slices.Clone(path), "--host=unix:///run/user/1000/atelier/server.sock"),
				"http":        append([]string{"--host", "http://ws1.example.ts.net:8443"}, path...),
				"json before": append([]string{"--json", "-H", "ws1"}, path...),
				"json after":  append(slices.Clone(path), "-H", "ws1", "--json"),
			} {
				t.Run("env="+env+"/"+strings.Join(path, "_")+"/"+name, func(t *testing.T) {
					ran, stdout, stderr, code := runStubbed(t, args)
					checkRefused(t, args, ran, stdout, stderr, code, hostRefusal("atelier "+strings.Join(path, " ")))
				})
			}
		}
	}
}

// TestLocalOnlyRefusesAtelierHost: every local-only command and subcommand
// fails with bad_request, before doing anything, when $ATELIER_HOST names
// another machine and -H/--host is left out or empty, so a shell that
// exports ATELIER_HOST=ws1 can't act on this machine by mistake.
func TestLocalOnlyRefusesAtelierHost(t *testing.T) {
	for _, env := range []string{"ws1", "unix:///run/user/1000/atelier/server.sock", "http://ws1.example.ts.net:8443"} {
		t.Setenv(client.HostEnv, env)
		for _, path := range localOnlyPaths(t) {
			for name, args := range map[string][]string{
				"no -H":       path,
				"empty after": append(slices.Clone(path), "-H", ""),
				"empty long":  append([]string{"--host="}, path...),
				"whitespace":  append(slices.Clone(path), "-H", " "),
				"json":        append(slices.Clone(path), "--json"),
				"json empty":  append([]string{"--json", "-H", ""}, path...),
			} {
				t.Run(env+"/"+strings.Join(path, "_")+"/"+name, func(t *testing.T) {
					ran, stdout, stderr, code := runStubbed(t, args)
					checkRefused(t, args, ran, stdout, stderr, code, envRefusal("atelier "+strings.Join(path, " "), env))
				})
			}
		}
	}
}

// TestLocalOnlyRunsLocally: local-only commands run when $ATELIER_HOST is
// unset, empty or local, and -H local overrides an $ATELIER_HOST that
// names another machine.
func TestLocalOnlyRunsLocally(t *testing.T) {
	for _, path := range localOnlyPaths(t) {
		for name, tc := range map[string]struct {
			env  *string
			args []string
		}{
			"unset":                    {nil, path},
			"empty":                    {ptr(""), path},
			"whitespace":               {ptr("  "), path},
			"local":                    {ptr("local"), path},
			"local, -H local":          {ptr("local"), append([]string{"-H", "local"}, path...)},
			"remote, -H local before":  {ptr("ws1"), append([]string{"-H", "local"}, path...)},
			"remote, -H local after":   {ptr("ws1"), append(slices.Clone(path), "-H", "local")},
			"remote, --host=local":     {ptr("ws1"), append(slices.Clone(path), "--host=local")},
			"remote, -H local, --json": {ptr("ws1"), append(slices.Clone(path), "-H", "local", "--json")},
		} {
			if slices.Contains(tc.args, "--json") && slices.Contains(refusesJSON, strings.Join(path, " ")) {
				// It refuses --json anyway (TestPlainTextRefusesJSON).
				continue
			}
			t.Run(strings.Join(path, "_")+"/"+name, func(t *testing.T) {
				t.Setenv(client.HostEnv, "")
				if tc.env == nil {
					os.Unsetenv(client.HostEnv)
				} else {
					t.Setenv(client.HostEnv, *tc.env)
				}
				if ran, _, stderr, code := runStubbed(t, tc.args); !ran || code != 0 || stderr != "" {
					t.Errorf("atelier %s: ran %v, exit %d: %q", strings.Join(tc.args, " "), ran, code, stderr)
				}
			})
		}
	}
}

func ptr[T any](v T) *T { return &v }

// TestLocalOnlyUnstubbed runs the footguns this guards against through the
// real command tree, with the server's service faked so nothing it would
// run goes unnoticed.
func TestLocalOnlyUnstubbed(t *testing.T) {
	runner, _ := fakeService(t, service.Linux)
	noCalls := func(t *testing.T) {
		t.Helper()
		if len(runner.calls) != 0 {
			t.Errorf("ran %q", runner.calls)
		}
		runner.calls = nil
	}

	t.Setenv(client.HostEnv, "ws1")
	stdout, stderr, code := cli(t, "", "server", "status")
	if code != 2 || stdout != "" || stderr != "atelier: bad_request: "+envRefusal("atelier server status", "ws1")+"\n" {
		t.Errorf("$ATELIER_HOST=ws1 server status: exit %d: %q %q", code, stdout, stderr)
	}
	noCalls(t)
	args := []string{"server", "uninstall", "--json"}
	stdout, stderr, code = cli(t, "", args...)
	checkRefused(t, args, false, stdout, stderr, code, envRefusal("atelier server uninstall", "ws1"))
	noCalls(t)
	stdout, stderr, code = cli(t, "", "doctor")
	if code != 2 || stdout != "" || stderr != "atelier: bad_request: "+envRefusal("atelier doctor", "ws1")+"\n" {
		t.Errorf("$ATELIER_HOST=ws1 doctor: exit %d: %q %q", code, stdout, stderr)
	}

	// -H local overrides it.
	stdout, stderr, code = cli(t, "", "-H", "local", "server", "status")
	if code != 0 || !strings.Contains(stdout, "server.sock  answering") {
		t.Errorf("$ATELIER_HOST=ws1 -H local server status: exit %d: %q %q", code, stdout, stderr)
	}
	runner.calls = nil

	// A remote -H is refused whatever $ATELIER_HOST is.
	t.Setenv(client.HostEnv, "")
	stdout, stderr, code = cli(t, "", "-H", "ws1", "server", "uninstall")
	if code != 2 || stdout != "" || stderr != "atelier: bad_request: "+hostRefusal("atelier server uninstall")+"\n" {
		t.Errorf("-H ws1 server uninstall: exit %d: %q %q", code, stdout, stderr)
	}
	noCalls(t)
}
