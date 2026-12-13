package mise

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Outdated is a tool whose installed version is older than the newest its
// config allows, as `mise outdated --json` reports it.
type Outdated struct {
	Name string
	// Requested is the config's request, such as lts or 20.
	Requested string
	// Current is the installed version, or "" when none is.
	Current string
	// Latest is the newest version the request allows, or the newest
	// overall with --bump.
	Latest string
	// Bump is the request `mise upgrade --bump` would write, when it would
	// change; only with --bump.
	Bump string
	// Config is the config file that requests the tool.
	Config string
}

// toolPattern is what a tool may be named, such as node, node@20,
// npm:prettier or aqua:cli/cli: never an option, nor anything a shell or
// mise's own parser could read as more than one argument.
var toolPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+:/@~-]*$`)

// ValidTool reports whether tool is a tool name, with an optional @version,
// that's safe to pass to mise.
func ValidTool(tool string) bool {
	return len(tool) <= 200 && toolPattern.MatchString(tool)
}

// OutdatedArgs are mise's arguments to list the outdated tools as JSON, of
// every tool in the config in dir if tools is empty. With bump, it compares
// against the newest release overall, not only the configured range.
func OutdatedArgs(dir string, bump bool, tools []string) []string {
	return outdatedArgs(dir, bump, tools, false)
}

// GlobalOutdatedArgs ignores project and environment overrides.
func GlobalOutdatedArgs(dir string, bump bool, tools []string) []string {
	return outdatedArgs(dir, bump, tools, true)
}

func outdatedArgs(dir string, bump bool, tools []string, global bool) []string {
	args := append(inDir(dir), "outdated", "--json")
	if global {
		args = append(args, "--global")
	}
	if bump {
		args = append(args, "--bump")
	}
	return withTools(args, tools)
}

// UpgradeArgs are mise's arguments to upgrade tools, every tool in the
// config globally if tools is empty, never asking for confirmation. With
// bump, it upgrades past the configured range and updates the config.
func UpgradeArgs(dir string, bump bool, tools []string) []string {
	args := append(inDir(dir), "--yes", "upgrade", "--global")
	if bump {
		args = append(args, "--bump")
	}
	return withTools(args, tools)
}

// inDir are mise's arguments to run in dir, if it's set.
func inDir(dir string) []string {
	if dir == "" {
		return nil
	}
	return []string{"--cd", dir}
}

func withTools(args, tools []string) []string {
	if len(tools) == 0 {
		return args
	}
	return append(append(args, "--"), tools...)
}

// ParseOutdated reads `mise outdated --json`: an object of the outdated
// tools, by name. They're returned sorted by name.
func ParseOutdated(data []byte) ([]Outdated, error) {
	if strings.TrimSpace(string(data)) == "" {
		return []Outdated{}, nil
	}
	var byName map[string]struct {
		Name      string `json:"name"`
		Requested string `json:"requested"`
		Current   string `json:"current"` // null when not installed
		Latest    string `json:"latest"`
		Bump      string `json:"bump"`
		Source    struct {
			Path string `json:"path"`
		} `json:"source"`
	}
	if err := json.Unmarshal(data, &byName); err != nil {
		return nil, fmt.Errorf("reading mise outdated: %w", err)
	}
	tools := make([]Outdated, 0, len(byName))
	for name, t := range byName {
		if t.Name != "" {
			name = t.Name
		}
		tools = append(tools, Outdated{
			Name:      name,
			Requested: t.Requested,
			Current:   t.Current,
			Latest:    t.Latest,
			Bump:      t.Bump,
			Config:    t.Source.Path,
		})
	}
	slices.SortFunc(tools, func(a, b Outdated) int { return strings.Compare(a.Name, b.Name) })
	return tools, nil
}
