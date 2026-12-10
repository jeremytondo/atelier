package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// localOnlyPaths is the path of every local-only command and its
// subcommands, such as ["os", "update"].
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
// replaced by one that records it ran, so a command that doesn't refuse
// -H changes nothing on this machine.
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

// TestLocalOnlyRefusesHost: every local-only command and subcommand fails
// with bad_request, before doing anything, when given -H/--host, wherever
// it's given and whatever it names.
func TestLocalOnlyRefusesHost(t *testing.T) {
	t.Setenv("ATELIER_HOST", "")
	for _, path := range localOnlyPaths(t) {
		cmdPath := "atelier " + strings.Join(path, " ")
		for name, args := range map[string][]string{
			"before":      append([]string{"-H", "ws1"}, path...),
			"after":       append(slices.Clone(path), "-H", "ws1"),
			"long local":  append(slices.Clone(path), "--host=local"),
			"json before": append([]string{"--json", "-H", "ws1"}, path...),
			"json after":  append(slices.Clone(path), "-H", "ws1", "--json"),
		} {
			t.Run(strings.Join(path, "_")+"/"+name, func(t *testing.T) {
				ran, stdout, stderr, code := runStubbed(t, args)
				if ran {
					t.Errorf("%s ran despite -H", cmdPath)
				}
				if code != 2 {
					t.Errorf("exit %d, want 2", code)
				}
				if stdout != "" {
					t.Errorf("printed %q on stdout, want nothing", stdout)
				}
				want := cmdPath + " works on this machine only; -H/--host doesn't apply"
				if !slices.Contains(args, "--json") {
					if stderr != "atelier: bad_request: "+want+"\n" {
						t.Errorf("stderr %q, want the bad_request for %q", stderr, want)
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
					t.Errorf("stderr %q, want the bad_request for %q", stderr, want)
				}
			})
		}
	}
}

// TestLocalOnlyIgnoresAtelierHost: $ATELIER_HOST, which a shell may set for
// the remote commands, doesn't stop local-only commands, and neither does an
// empty -H "", which means no -H, as it does for every other command.
func TestLocalOnlyIgnoresAtelierHost(t *testing.T) {
	t.Setenv("ATELIER_HOST", "ws1")
	for _, path := range localOnlyPaths(t) {
		for name, args := range map[string][]string{
			"no -H":       path,
			"empty after": append(slices.Clone(path), "-H", ""),
			"empty long":  append([]string{"--host="}, path...),
		} {
			t.Run(strings.Join(path, "_")+"/"+name, func(t *testing.T) {
				if ran, _, stderr, code := runStubbed(t, args); !ran || code != 0 {
					t.Errorf("atelier %s with $ATELIER_HOST: ran %v, exit %d: %s", strings.Join(args, " "), ran, code, stderr)
				}
			})
		}
	}
	// And unstubbed, end to end.
	stdout, stderr, code := cli(t, "", "version")
	if code != 0 || !strings.HasPrefix(stdout, "Atelier Core") {
		t.Errorf("version with $ATELIER_HOST: exit %d: %q %q", code, stdout, stderr)
	}
}

// TestLocalOnlyRefusesHostUnstubbed runs the footgun this guards against
// through the real command tree, on a machine set up so os update fails
// differently if it ever runs.
func TestLocalOnlyRefusesHostUnstubbed(t *testing.T) {
	saved := atelierLinux
	t.Cleanup(func() { atelierLinux = saved })
	atelierLinux = func() (string, bool) { return "", false }
	stdout, stderr, code := cli(t, "", "-H", "ws1", "os", "update", "--reboot")
	if code != 2 || stdout != "" || stderr != "atelier: bad_request: atelier os update works on this machine only; -H/--host doesn't apply\n" {
		t.Errorf("-H ws1 os update --reboot: exit %d: %q %q", code, stdout, stderr)
	}
}
