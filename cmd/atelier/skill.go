package main

import (
	"embed"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/version"
)

//go:embed skill/skill.md
var agentGuide string

//go:embed skill/mac-test.md skill/mac-test-setup.md skill/mac-test-accessibility.sh skill/mac-test-installer.sh
var topicGuides embed.FS

// guide is the agent guide skill show prints, for this binary's version and
// exit codes.
func guide() string {
	var rows strings.Builder
	for _, c := range exitCodes {
		fmt.Fprintf(&rows, "| %d | `%s` | %s |\n", c.exit, c.code, c.advice)
	}
	fmt.Fprintf(&rows, "| 1 | anything else, such as `internal` | Report it; retrying won't help. |")
	var jobs strings.Builder
	for i, e := range jobExits {
		if i > 0 {
			jobs.WriteString("\n")
		}
		fmt.Fprintf(&jobs, "| %d | `%s` | %s |", e.exit, e.state, e.advice)
	}
	return strings.NewReplacer(
		"{{version}}", version.String(),
		"{{default_timeout}}", defaultTimeout.String(),
		"{{exit_codes}}", rows.String(),
		"{{job_exit_codes}}", jobs.String(),
	).Replace(agentGuide)
}

// skillMarker marks a SKILL.md that skill setup installed, so skill remove
// deletes only those.
const skillMarker = "<!-- Installed by `atelier skill setup`; `atelier skill remove` deletes it. -->"

// skillFile is the SKILL.md skill setup installs. It only points at skill
// show, so the guide agents read is always the installed binary's.
const skillFile = `---
name: atelier
description: Inspect and operate Atelier machines (Linux workstations, VMs and Macs) with the atelier CLI and its self-describing JSON-RPC API, using --host to select machines or --endpoint for an exact address. Use it for disposable Mac app testing, host identity, server status, API discovery, live events and Atelier API calls.
---

` + skillMarker + `

# Atelier

The guide to Atelier comes from the installed ` + "`atelier`" + ` binary, so it always matches the CLI. Before using Atelier, run:

` + "```sh\natelier skill show\n```" + `

and follow what it prints. In short: run ` + "`atelier whoami --json`" + ` first to confirm the machine, find methods with ` + "`atelier api list --json`" + ` and ` + "`atelier api describe <method>`" + `, call them with ` + "`atelier api call <method> '<json params>'`" + `, and branch on exit codes and ` + "`error.data.code`" + `.
`

func newSkillCmd(g *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "skill",
		Short: "Show the agent guide, and install it as a skill for coding agents",
		Long: `Atelier's guide for coding agents is built into this binary. show prints it.
setup installs local launchers for Claude Code, Codex and Antigravity.
They read the guide with atelier skill show. On startup the server refreshes
outdated launchers installed by setup, unless run with --local-only.
status shows where it's installed, and remove deletes what setup installed.`,
		RunE: g.group,
	}
	cmd.AddCommand(newSkillShowCmd(g), newSkillSetupCmd(g), newSkillStatusCmd(g), newSkillRemoveCmd(g))
	return cmd
}

func newSkillShowCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:       "show [mac-test|mac-test-setup|mac-test-accessibility|mac-test-installer]",
		Short:     "Print an agent guide or a Mac test script",
		Long:      "Print the agent guide, mac-test for disposable app tests or mac-test-setup for operators. mac-test-accessibility prints the guest shell probe. mac-test-installer prints its offline guest installer.",
		ValidArgs: []string{"mac-test", "mac-test-setup", "mac-test-accessibility", "mac-test-installer"},
		Args:      cobra.MatchAll(cobra.MaximumNArgs(1), cobra.OnlyValidArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := g.refuseJSON(cmd, "prints plain text"); err != nil {
				return err
			}
			if len(args) == 1 {
				ext := ".md"
				if args[0] == "mac-test-accessibility" || args[0] == "mac-test-installer" {
					ext = ".sh"
				}
				data, err := topicGuides.ReadFile("skill/" + args[0] + ext)
				if err != nil {
					return err
				}
				if args[0] == "mac-test-installer" {
					probe, err := topicGuides.ReadFile("skill/mac-test-accessibility.sh")
					if err != nil {
						return err
					}
					data = []byte(strings.Replace(string(data), "# INSERT_PROBE\n", string(probe), 1))
				}
				_, err = cmd.OutOrStdout().Write(data)
				return err
			}
			_, err := io.WriteString(cmd.OutOrStdout(), guide())
			return err
		},
	}
}

// agentFlag selects agents by ID.
func agentFlag(cmd *cobra.Command, agents *[]string) {
	ids := make([]string, len(skillAgents))
	for i, a := range skillAgents {
		ids[i] = a.id
	}
	cmd.Flags().StringSliceVar(agents, "agent", nil, "the `agent` to act for: "+strings.Join(ids, " or ")+"; repeat it for more")
}

// selectAgents returns the agents ids names, or every agent if ids is empty.
func selectAgents(ids []string) ([]skillAgent, error) {
	if len(ids) == 0 {
		return skillAgents, nil
	}
	var agents []skillAgent
	for _, a := range skillAgents {
		if slices.Contains(ids, a.id) {
			agents = append(agents, a)
		}
	}
	for _, id := range ids {
		if !slices.ContainsFunc(skillAgents, func(a skillAgent) bool { return a.id == id }) {
			return nil, rpc.Errorf(rpc.CodeBadRequest, "unknown agent %q; use claude, codex or antigravity", id)
		}
	}
	return agents, nil
}

func newSkillSetupCmd(g *globalFlags) *cobra.Command {
	var ids []string
	cmd := &cobra.Command{
		Use:   "setup [--agent AGENT]... [--json]",
		Short: "Install or update the skill for coding agents",
		Long: `Install in detected agent homes or select agents explicitly with --agent.
Claude Code uses ~/.claude, Codex uses ~/.agents, and Antigravity uses
~/.gemini/config. CLAUDE_CONFIG_DIR and CODEX_HOME override the first two.
An existing ~/.codex also identifies Codex.

Setup replaces links to an Atelier-managed ~/.codex/skills/atelier with
independent directories. It leaves the old source in place while migrating.
Other links and unmanaged skills are left alone and reported with exit 5.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			agents, err := selectAgents(ids)
			if err != nil {
				return err
			}
			results, setupErr := installSkills(agents, len(ids) == 0)
			if len(results) == 0 && setupErr == nil {
				return rpc.NewError(rpc.CodeNotFound, "no coding agent found; select one with --agent")
			}
			if err := printSkills(cmd, g, results); err != nil {
				return err
			}
			return setupErr
		},
	}
	agentFlag(cmd, &ids)
	return cmd
}

func newSkillStatusCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "status [--json]",
		Short: "Show where the skill is installed, and whether it's current",
		Long: `Shows, for each agent, the skill's path and state: installed, outdated (an
older launcher), linked (run atelier skill setup to migrate), missing, or
unmanaged. Legacy Codex is the original source, if still installed.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var results []skillInstall
			for _, a := range installedSkillTargets() {
				in, err := inspectSkill(a)
				if err != nil {
					return err
				}
				results = append(results, in)
			}
			return printSkills(cmd, g, results)
		},
	}
}

func newSkillRemoveCmd(g *globalFlags) *cobra.Command {
	var ids []string
	cmd := &cobra.Command{
		Use:   "remove [--agent AGENT]... [--json]",
		Short: "Delete the skill setup installed",
		Long: `Remove Atelier-managed launchers or their legacy links. With no --agent,
also remove the old Codex source. Leave unrelated files and links alone.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			agents, err := selectAgents(ids)
			if err != nil {
				return err
			}
			if len(ids) == 0 {
				agents = installedSkillTargets()
			}
			var results []skillInstall
			for _, a := range agents {
				in, err := inspectSkill(a)
				if err != nil {
					return err
				}
				if in.State == skillLinked {
					if err := os.Remove(filepath.Dir(in.Path)); err != nil {
						return err
					}
					in.State = skillMissing
				} else if in.State == skillInstalled || in.State == skillOutdated {
					if err := os.Remove(in.Path); err != nil {
						return err
					}
					// Only if it's now empty.
					if info, err := os.Lstat(filepath.Dir(in.Path)); err == nil && info.IsDir() {
						os.Remove(filepath.Dir(in.Path))
					}
					in.State = skillMissing
				}
				results = append(results, in)
			}
			return printSkills(cmd, g, results)
		},
	}
	agentFlag(cmd, &ids)
	return cmd
}

func printSkills(cmd *cobra.Command, g *globalFlags, results []skillInstall) error {
	if g.json {
		return printValue(cmd.OutOrStdout(), results)
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	for _, in := range results {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", in.Name, in.State, in.Path)
	}
	return tw.Flush()
}
