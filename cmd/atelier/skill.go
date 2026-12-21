package main

import (
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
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

// skillAgent is a coding agent skill setup can install the skill for.
type skillAgent struct {
	id, name string
	// env overrides the agent's home directory, which is home/dir otherwise.
	env, dir string
}

// The skill lives at <agent home>/skills/atelier/SKILL.md for each agent.
var skillAgents = []skillAgent{
	{id: "claude", name: "Claude Code", env: "CLAUDE_CONFIG_DIR", dir: ".claude"},
	{id: "codex", name: "Codex", env: "CODEX_HOME", dir: ".codex"},
}

func (a skillAgent) home() (string, error) {
	if dir := os.Getenv(a.env); dir != "" {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, a.dir), nil
}

// Skill states.
const (
	skillMissing   = "missing"
	skillInstalled = "installed"
	skillOutdated  = "outdated"
	// skillUnmanaged is a SKILL.md skill setup didn't install, which it
	// leaves alone.
	skillUnmanaged = "unmanaged"
)

// skillInstall is where an agent's skill is, and its state.
type skillInstall struct {
	Agent string `json:"agent"`
	Name  string `json:"name"`
	Path  string `json:"path"`
	// Detected is whether the agent's home directory exists.
	Detected bool   `json:"detected"`
	State    string `json:"state"`
}

func inspectSkill(a skillAgent) (skillInstall, error) {
	home, err := a.home()
	if err != nil {
		return skillInstall{}, err
	}
	in := skillInstall{Agent: a.id, Name: a.name, Path: filepath.Join(home, "skills", "atelier", "SKILL.md")}
	if info, err := os.Stat(home); err == nil && info.IsDir() {
		in.Detected = true
	}
	// A symlink, directory or anything else but a regular file is never
	// setup's, so setup never writes through it and remove never deletes it.
	info, err := os.Lstat(in.Path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		in.State = skillMissing
		return in, nil
	case err != nil:
		return in, err
	case !info.Mode().IsRegular():
		in.State = skillUnmanaged
		return in, nil
	}
	data, err := os.ReadFile(in.Path)
	switch {
	case err != nil:
		return in, err
	case string(data) == skillFile:
		in.State = skillInstalled
	case strings.Contains(string(data), skillMarker):
		in.State = skillOutdated
	default:
		in.State = skillUnmanaged
	}
	return in, nil
}

func newSkillCmd(g *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "skill",
		Short: "Show the agent guide, and install it as a skill for coding agents",
		Long: `Atelier's guide for coding agents is built into this binary. show prints it.
setup installs a small skill for Claude Code (~/.claude/skills/atelier) and
Codex (~/.codex/skills/atelier) that tells the agent to run atelier skill show,
so upgrading atelier updates what agents know. status shows where it's
installed, and remove deletes what setup installed.`,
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
			return nil, rpc.Errorf(rpc.CodeBadRequest, "unknown agent %q; use claude or codex", id)
		}
	}
	return agents, nil
}

func newSkillSetupCmd(g *globalFlags) *cobra.Command {
	var ids []string
	cmd := &cobra.Command{
		Use:   "setup [--agent AGENT]... [--json]",
		Short: "Install or update the skill for coding agents",
		Long: `Installs the skill for every agent whose home directory exists (~/.claude,
~/.codex, or $CLAUDE_CONFIG_DIR and $CODEX_HOME), or for those --agent names.
A SKILL.md that setup didn't install is left alone, and setup exits 5.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			agents, err := selectAgents(ids)
			if err != nil {
				return err
			}
			var results []skillInstall
			var refused []string
			for _, a := range agents {
				in, err := inspectSkill(a)
				if err != nil {
					return err
				}
				if len(ids) == 0 && !in.Detected {
					continue
				}
				switch in.State {
				case skillUnmanaged:
					refused = append(refused, in.Path)
				case skillMissing, skillOutdated:
					if err := os.MkdirAll(filepath.Dir(in.Path), 0o755); err != nil {
						return err
					}
					if err := os.WriteFile(in.Path, []byte(skillFile), 0o644); err != nil {
						return err
					}
					in.State = skillInstalled
				}
				results = append(results, in)
			}
			if len(results) == 0 {
				return rpc.NewError(rpc.CodeNotFound, "found no coding agent (~/.claude or ~/.codex); name one with --agent claude or --agent codex")
			}
			if err := printSkills(cmd, g, results); err != nil {
				return err
			}
			if len(refused) > 0 {
				return rpc.Errorf(rpc.CodeRefused, "left %s alone: atelier didn't install it; move it away and run atelier skill setup again", strings.Join(refused, " and "))
			}
			return nil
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
older atelier installed it; run atelier skill setup), missing, or unmanaged
(a SKILL.md atelier didn't install).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var results []skillInstall
			for _, a := range skillAgents {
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
		Long:  `Deletes the SKILL.md atelier skill setup installed, for every agent or those --agent names. Anything else is left alone.`,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			agents, err := selectAgents(ids)
			if err != nil {
				return err
			}
			var results []skillInstall
			for _, a := range agents {
				in, err := inspectSkill(a)
				if err != nil {
					return err
				}
				if in.State == skillInstalled || in.State == skillOutdated {
					if err := os.Remove(in.Path); err != nil {
						return err
					}
					// Only if it's now empty.
					os.Remove(filepath.Dir(in.Path))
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
