package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/service"
)

// plainTextWhy is why each command in refusesJSON refuses --json, as its
// error says.
var plainTextWhy = map[string]string{
	"setup":       "shows its progress as plain text",
	"server logs": "prints the log as is",
	"skill show":  "prints the guide as Markdown",
}

// TestPlainTextRefusesJSON: every command whose output is plain text
// (refusesJSON), and every command group run without a subcommand, atelier
// included, fails with bad_request, exit 2, before doing anything, when
// given --json, before or after the command: the error is one line of JSON
// on stderr, and stdout is empty.
func TestPlainTextRefusesJSON(t *testing.T) {
	// A server logs that isn't refused never reads this machine's log.
	fakeService(t, service.Linux)

	root := newRootCmd(nil)
	refusals := map[string]string{}
	for _, path := range refusesJSON {
		why, ok := plainTextWhy[path]
		if !ok {
			t.Fatalf("refusesJSON names %q, which plainTextWhy doesn't", path)
		}
		refusals[path] = why
	}
	var walk func(cmd *cobra.Command, path []string)
	walk = func(cmd *cobra.Command, path []string) {
		if cmd.Hidden {
			return
		}
		// A command with subcommands that names --json, as os does, prints
		// JSON itself; the rest are groups.
		if cmd.HasSubCommands() && !strings.Contains(cmd.Use, "--json") {
			refusals[strings.Join(path, " ")] = "without a subcommand prints its help"
		}
		for _, sub := range cmd.Commands() {
			walk(sub, append(slices.Clone(path), sub.Name()))
		}
	}
	walk(root, nil)

	for path, why := range refusals {
		words := strings.Fields(path)
		if cmd, _, err := root.Find(words); err != nil || len(words) > 0 && cmd == root {
			t.Fatalf("%q isn't a command", path)
		}
		want := strings.TrimSpace("atelier "+path) + " " + why + "; --json doesn't apply"
		for _, args := range [][]string{append(slices.Clone(words), "--json"), append([]string{"--json"}, words...)} {
			t.Run(strings.Join(args, " "), func(t *testing.T) {
				var ran bool
				var stdout, stderr string
				var code int
				if path == "setup" {
					// Stubbed, so a setup that isn't refused changes nothing.
					ran, stdout, stderr, code = runStubbed(t, args)
				} else {
					stdout, stderr, code = cli(t, "", args...)
				}
				checkRefused(t, args, ran, stdout, stderr, code, want)
			})
		}
	}
}

// TestGroupsStillShowHelp: without --json, atelier and its command groups
// still show their help, exit 0.
func TestGroupsStillShowHelp(t *testing.T) {
	for _, args := range [][]string{{}, {"server"}, {"skill"}} {
		stdout, stderr, code := cli(t, "", args...)
		if code != 0 || stderr != "" || !strings.Contains(stdout, "Usage:") {
			t.Errorf("atelier %s: exit %d, printed %q, %q; want its help", strings.Join(args, " "), code, stdout, stderr)
		}
	}
}
