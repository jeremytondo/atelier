package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/service"
)

// jsonError is the error fail prints with --json.
type jsonError struct {
	Error struct {
		Message string `json:"message"`
		Data    struct {
			Code string `json:"code"`
		} `json:"data"`
	} `json:"error"`
}

// TestPlainTextRefusesJSON: every command whose output is plain text
// (refusesJSON), and every command group run without a subcommand, atelier
// included, fails with bad_request, exit 2, before doing anything, when
// given --json, before or after the command: the error is one line of JSON
// on stderr, naming the command, and stdout is empty.
func TestPlainTextRefusesJSON(t *testing.T) {
	// A server logs that isn't refused would read the log through runner.
	runner, _ := fakeService(t, service.Linux)

	root := newRootCmd(nil)
	paths := slices.Clone(refusesJSON)
	var walk func(cmd *cobra.Command, path []string)
	walk = func(cmd *cobra.Command, path []string) {
		if cmd.Hidden {
			return
		}
		// A command with subcommands that names --json, as os does, prints
		// JSON itself; the rest are groups.
		if cmd.HasSubCommands() && !strings.Contains(cmd.Use, "--json") {
			paths = append(paths, strings.Join(path, " "))
		}
		for _, sub := range cmd.Commands() {
			walk(sub, append(slices.Clone(path), sub.Name()))
		}
	}
	walk(root, nil)

	for _, path := range paths {
		words := strings.Fields(path)
		if cmd, _, err := root.Find(words); err != nil || len(words) > 0 && cmd == root {
			t.Fatalf("%q isn't a command", path)
		}
		forms := [][]string{append(slices.Clone(words), "--json")}
		if len(words) > 0 {
			forms = append(forms, append([]string{"--json"}, words...))
		}
		for _, args := range forms {
			t.Run(strings.Join(args, " "), func(t *testing.T) {
				runner.calls = nil
				var ran bool
				var stdout, stderr string
				var code int
				if path == "setup" {
					// Stubbed, so a setup that isn't refused changes nothing.
					ran, stdout, stderr, code = runStubbed(t, args)
				} else {
					stdout, stderr, code = cli(t, "", args...)
				}
				if ran || len(runner.calls) != 0 {
					t.Errorf("ran, calling %q", runner.calls)
				}
				if code != 2 || stdout != "" {
					t.Errorf("exit %d, printed %q; want exit 2 and nothing on stdout", code, stdout)
				}
				var got jsonError
				oneLine(t, stderr, &got)
				prefix := strings.TrimSpace("atelier "+path) + " "
				if got.Error.Data.Code != "bad_request" || !strings.HasPrefix(got.Error.Message, prefix) || !strings.HasSuffix(got.Error.Message, "; --json doesn't apply") {
					t.Errorf("stderr %q, want a bad_request for %s --json", stderr, strings.TrimSpace(prefix))
				}
			})
		}
	}
}

// TestRootRefusesUnknownCommand: atelier fails with bad_request, exit 2, on
// a command it doesn't have, as every command group does.
func TestRootRefusesUnknownCommand(t *testing.T) {
	const want = `unknown command "nope" for "atelier"; see atelier --help`
	stdout, stderr, code := cli(t, "", "nope")
	if code != 2 || stdout != "" || stderr != "atelier: bad_request: "+want+"\n" {
		t.Errorf("atelier nope: exit %d, printed %q, %q; want exit 2 and the bad_request %q", code, stdout, stderr, want)
	}
	for _, args := range [][]string{{"nope", "--json"}, {"--json", "nope"}} {
		stdout, stderr, code := cli(t, "", args...)
		var got jsonError
		oneLine(t, stderr, &got)
		if code != 2 || stdout != "" || got.Error.Data.Code != "bad_request" || got.Error.Message != want {
			t.Errorf("atelier %s: exit %d, printed %q, %q; want exit 2 and the bad_request %q", strings.Join(args, " "), code, stdout, stderr, want)
		}
	}
}

// TestGroupsStillShowHelp: without --json, atelier and its command groups
// still show their help, exit 0, as do help and --help, with --json too.
func TestGroupsStillShowHelp(t *testing.T) {
	for _, args := range [][]string{{}, {"server"}, {"skill"}, {"completion"}, {"help"}, {"help", "server"}, {"--help", "--json"}, {"server", "--help", "--json"}} {
		stdout, stderr, code := cli(t, "", args...)
		if code != 0 || stderr != "" || !strings.Contains(stdout, "Usage:") {
			t.Errorf("atelier %s: exit %d, printed %q, %q; want its help", strings.Join(args, " "), code, stdout, stderr)
		}
	}
	stdout, stderr, code := cli(t, "", "completion", "bash")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "bash completion") {
		t.Errorf("atelier completion bash: exit %d, printed %q, %q; want the script", code, stdout, stderr)
	}
}
