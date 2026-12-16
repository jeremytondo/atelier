package main

import (
	"context"
	"errors"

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

// TestMain clears server settings a developer's shell may export, so
// tests that run local-only commands aren't refused for it. Tests that
// need it set it themselves. And atelier os never runs sudo or bootc on
// this machine, which may run Atelier OS: tests that run it here give it a
// fake (localOS).
func TestMain(m *testing.M) {
	os.Unsetenv(client.ServerEnv)
	os.Unsetenv("ATELIER_HOST")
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
		cmd, _, err := root.Find(strings.Fields(name))
		if err != nil || cmd == root {
			t.Fatalf("localOnly names %q, which isn't a command", name)
		}
		walk(cmd, strings.Fields(name))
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

func flagRefusal(cmdPath string) string {
	return cmdPath + " works on this machine only. Drop --host or --endpoint"
}
func envRefusal(cmdPath, env string) string {
	return "ATELIER_SERVER is obsolete. Unset it and use --host NAME or --endpoint ADDRESS"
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

// TestLocalOnlyRefusesRemote: every local-only command and subcommand fails
// with bad_request, before doing anything, when given a -S/--server other
// than local, wherever it's given and whatever $ATELIER_SERVER is.
func TestLocalOnlyRefusesRemote(t *testing.T) {
	for _, env := range []string{""} {
		t.Setenv(client.ServerEnv, env)
		for _, path := range localOnlyPaths(t) {
			for name, args := range map[string][]string{
				"before":      append([]string{"--host", "ws1"}, path...),
				"after":       append(slices.Clone(path), "--host", "ws1"),
				"unix":        append(slices.Clone(path), "--endpoint=unix:///run/user/1000/atelier/server.sock"),
				"http":        append([]string{"--endpoint", "http://ws1.example.ts.net:8443"}, path...),
				"json before": append([]string{"--json", "--host", "ws1"}, path...),
				"json after":  append(slices.Clone(path), "--host", "ws1", "--json"),
			} {
				t.Run("env="+env+"/"+strings.Join(path, "_")+"/"+name, func(t *testing.T) {
					ran, stdout, stderr, code := runStubbed(t, args)
					checkRefused(t, args, ran, stdout, stderr, code, flagRefusal("atelier "+strings.Join(path, " ")))
				})
			}
		}
	}
}

// TestLocalOnlyRefusesAtelierServer: every local-only command and subcommand
// fails with bad_request, before doing anything, when $ATELIER_SERVER names
// another machine and -S/--server is left out, so a shell that
// exports ATELIER_SERVER=ws1 can't act on this machine by mistake.
func TestLocalOnlyRefusesAtelierServer(t *testing.T) {
	for _, env := range []string{"ws1", "unix:///run/user/1000/atelier/server.sock", "http://ws1.example.ts.net:8443"} {
		t.Setenv(client.ServerEnv, env)
		for _, path := range localOnlyPaths(t) {
			for name, args := range map[string][]string{
				"no -S": path,
				"json":  append(slices.Clone(path), "--json"),
			} {
				t.Run(env+"/"+strings.Join(path, "_")+"/"+name, func(t *testing.T) {
					ran, stdout, stderr, code := runStubbed(t, args)
					checkRefused(t, args, ran, stdout, stderr, code, envRefusal("atelier "+strings.Join(path, " "), env))
				})
			}
		}
	}
}

// TestLocalOnlyRunsLocally: local-only commands run when $ATELIER_SERVER is
// unset, empty or local, and -S local overrides an $ATELIER_SERVER that
// names another machine.
func TestLocalOnlyRunsLocally(t *testing.T) {
	for _, path := range localOnlyPaths(t) {
		for name, tc := range map[string]struct {
			env  *string
			args []string
		}{
			"unset": {nil, path},
			"empty": {ptr(""), path},
			"self":  {nil, append(slices.Clone(path), "--host", "@self")}} {
			if slices.Contains(tc.args, "--json") && slices.Contains(refusesJSON, strings.Join(path, " ")) {
				// It refuses --json anyway (TestPlainTextRefusesJSON).
				continue
			}
			t.Run(strings.Join(path, "_")+"/"+name, func(t *testing.T) {
				t.Setenv(client.ServerEnv, "")
				if tc.env == nil {
					os.Unsetenv(client.ServerEnv)
				} else {
					t.Setenv(client.ServerEnv, *tc.env)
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

	t.Setenv(client.ServerEnv, "ws1")
	stdout, stderr, code := cli(t, "", "server", "status")
	if code != 2 || stdout != "" || stderr != "atelier: bad_request: "+envRefusal("atelier server status", "ws1")+"\n" {
		t.Errorf("$ATELIER_SERVER=ws1 server status: exit %d: %q %q", code, stdout, stderr)
	}
	noCalls(t)
	args := []string{"server", "uninstall", "--json"}
	stdout, stderr, code = cli(t, "", args...)
	checkRefused(t, args, false, stdout, stderr, code, envRefusal("atelier server uninstall", "ws1"))
	noCalls(t)
	stdout, stderr, code = cli(t, "", "doctor")
	if code != 2 || stdout != "" || stderr != "atelier: bad_request: "+envRefusal("atelier doctor", "ws1")+"\n" {
		t.Errorf("$ATELIER_SERVER=ws1 doctor: exit %d: %q %q", code, stdout, stderr)
	}

	t.Setenv(client.ServerEnv, "")
	stdout, stderr, code = cli(t, "", "--host", "@self", "server", "status")
	if code != 0 || !strings.Contains(stdout, "server.sock  answering") {
		t.Errorf("$ATELIER_SERVER=ws1 -S local server status: exit %d: %q %q", code, stdout, stderr)
	}
	runner.calls = nil

	// A remote -S is refused whatever $ATELIER_SERVER is.
	t.Setenv(client.ServerEnv, "")
	stdout, stderr, code = cli(t, "", "--host", "ws1", "server", "uninstall")
	if code != 2 || stdout != "" || stderr != "atelier: bad_request: "+flagRefusal("atelier server uninstall")+"\n" {
		t.Errorf("-S ws1 server uninstall: exit %d: %q %q", code, stdout, stderr)
	}
	noCalls(t)
}

// A stale default must also stop commands that can change this machine
// without ever opening a connection.
func TestStaleServerSetting(t *testing.T) {
	t.Setenv("ATELIER_HOST", "mini")
	for _, args := range append(localOnlyPaths(t), []string{"os", "update"}, []string{"version"}) {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			args = append(slices.Clone(args), "--json")
			ran, stdout, stderr, code := runStubbed(t, args)
			checkRefused(t, args, ran, stdout, stderr, code, "ATELIER_HOST is obsolete. Unset it and use --host NAME or --endpoint ADDRESS")
		})
	}
}

// Reject a blank flag before a local action or a fallback to a peer.
func TestBlankServerFlag(t *testing.T) {
	for _, env := range []string{""} {
		t.Setenv(client.ServerEnv, env)
		for _, path := range append(localOnlyPaths(t), []string{"os", "update"}, []string{"version"}) {
			for _, args := range [][]string{
				append([]string{"--endpoint="}, path...),
				append(slices.Clone(path), "--endpoint", " ", "--json"),
			} {
				ran, stdout, stderr, code := runStubbed(t, args)
				checkRefused(t, args, ran, stdout, stderr, code, "use one nonempty --endpoint without --host")
			}
		}
	}
}

func TestLegacyLaunchAgent(t *testing.T) {
	for _, tc := range []struct {
		args, server, host string
		allow              bool
	}{
		{"server run --log", "local", "", true},
		{"server run --socket /isolated/server.sock", "local", "", true},
		{"server run --log", "mini", "", false},
		{"server run --log", "local", "mini", false},
		{"server run --log --host mini", "local", "", false},
		{"server run --log --request-timeout=-1s", "local", "", false},
		{"server restart", "local", "", false},
		{"status", "local", "", false},
	} {
		t.Setenv(client.ServerEnv, tc.server)
		t.Setenv("ATELIER_HOST", tc.host)
		ran, _, stderr, code := runStubbed(t, strings.Fields(tc.args))
		if ran != tc.allow || (code == 0) != tc.allow {
			t.Errorf("%+v ran %v, exit %d: %s", tc, ran, code, stderr)
		}
	}
}
