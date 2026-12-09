package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

var updateSurface = flag.Bool("update", false, "rewrite docs/surface.md from the current API and CLI")

const surfacePath = "../../docs/surface.md"

// namespaceCLI maps every registered RPC namespace to how it is reached from
// the CLI. TestSurfaceInvariants requires this table to stay in lockstep with
// the registered server namespaces plus the Mac provider.
var namespaceCLI = map[string]string{
	"events":   "`atelier events` (`/ws`)",
	"fleet":    "`atelier fleet`",
	"help":     "`atelier api list`, `atelier api describe`",
	"host":     "`atelier api call`",
	"mac":      "`atelier api call` (`atelier-mac` on Mac)",
	"mise":     "`atelier api call`",
	"op":       "`atelier op`",
	"os":       "`atelier os` (local) / `atelier api call`",
	"provider": "local `/ws` only (providers like `Atelier.app`)",
	"rex":      "`atelier api call`",
	"server":   "`atelier status`, `atelier whoami`",
	"service":  "`atelier service`",
	"t3":       "`atelier api call`",
}

// guideLocalCommands are top-level CLI commands meant for humans setting up or
// inspecting this machine directly, rather than agents driving the API.
var guideLocalCommands = map[string]bool{
	"setup":   true,
	"os":      true,
	"version": true,
	"doctor":  true,
}

func TestSurface(t *testing.T) {
	got := renderSurface(t)
	if *updateSurface {
		if err := os.WriteFile(surfacePath, []byte(got), 0o644); err != nil {
			t.Fatalf("writing %s: %v", surfacePath, err)
		}
		return
	}
	want, err := os.ReadFile(surfacePath)
	if err != nil {
		t.Fatalf("reading %s (run `mise run core:surface` to generate it): %v", surfacePath, err)
	}
	if diff := cmp.Diff(string(want), got); diff != "" {
		t.Errorf("docs/surface.md is out of date; run `mise run core:surface` to update it (-committed +generated):\n%s", diff)
	}
}

func TestSurfaceInvariants(t *testing.T) {
	catalog := fullCatalog(t)
	seenNS := map[string]bool{}
	for _, m := range catalog.Methods {
		ns, _, ok := strings.Cut(m.Name, ".")
		if !ok {
			t.Errorf("method %q has no namespace prefix", m.Name)
		}
		seenNS[ns] = true
		if m.Summary == "" {
			t.Errorf("method %s: summary is empty", m.Name)
		}
		if m.Safety != rpc.ReadOnly && m.Safety != rpc.Mutating {
			t.Errorf("method %s: unexpected safety %q", m.Name, m.Safety)
		}
		if m.Params == nil || m.Params.Type != "object" || m.Params.AdditionalProperties != false {
			t.Errorf("method %s: params must be a closed object schema", m.Name)
		}
		if m.Result == nil {
			t.Errorf("method %s: result schema is nil", m.Name)
		}
		if len(m.Examples) == 0 {
			t.Errorf("method %s: must define at least one example", m.Name)
		}
		if _, ok := namespaceCLI[ns]; !ok {
			t.Errorf("namespace %q is registered on the server but missing from namespaceCLI in cmd/atelier/surface_test.go", ns)
		}
	}
	for ns := range namespaceCLI {
		if !seenNS[ns] {
			t.Errorf("namespaceCLI lists %q, which has no registered methods", ns)
		}
	}

	// CLI tree invariants: every command is documented, leaf commands declare
	// Args, parent commands reject unknown subcommands, and flags are kebab-case.
	flagNameRe := regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)
	root := newRootCmd(nil)
	var checkCmd func(cmd *cobra.Command, isRoot bool)
	checkCmd = func(cmd *cobra.Command, isRoot bool) {
		if cmd.Hidden {
			return
		}
		if cmd.Short == "" {
			t.Errorf("CLI command %q has empty Short description", cmd.CommandPath())
		}
		if !isRoot {
			if cmd.HasSubCommands() {
				if cmd.RunE == nil && cmd.Args == nil {
					t.Errorf("CLI parent command %q must set RunE (e.g. group) or Args so unknown subcommands aren't silently ignored", cmd.CommandPath())
				}
			} else if cmd.Args == nil {
				t.Errorf("CLI leaf command %q must explicitly set Args", cmd.CommandPath())
			}
		}
		cmd.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) {
			if f.Hidden || f.Name == "help" {
				return
			}
			if !flagNameRe.MatchString(f.Name) {
				t.Errorf("CLI command %q flag --%s must be kebab-case", cmd.CommandPath(), f.Name)
			}
			if strings.TrimSpace(f.Usage) == "" {
				t.Errorf("CLI command %q flag --%s has empty usage text", cmd.CommandPath(), f.Name)
			}
		})
		for _, sub := range cmd.Commands() {
			checkCmd(sub, false)
		}
	}
	checkCmd(root, true)

	// Agent guide coverage: every top-level command and API namespace should
	// either be documented in skill/guide.md or explicitly excluded.
	text := guide()
	for _, sub := range root.Commands() {
		if sub.Hidden || guideLocalCommands[sub.Name()] {
			continue
		}
		needle := "atelier " + sub.Name()
		if !strings.Contains(text, needle) && !strings.Contains(text, "-H ws1 "+sub.Name()) {
			t.Errorf("top-level command %q isn't mentioned in cmd/atelier/skill/guide.md (document it there or add it to guideLocalCommands)", sub.Name())
		}
	}
	for ns := range seenNS {
		if !strings.Contains(text, ns+".") && !strings.Contains(text, "atelier "+ns) {
			t.Errorf("API namespace %q isn't mentioned in cmd/atelier/skill/guide.md", ns)
		}
	}
}

func fullCatalog(t *testing.T) rpc.Catalog {
	t.Helper()
	dir := t.TempDir()
	srv, err := server.New(server.Config{
		SocketPath: filepath.Join(dir, "server.sock"),
		HostIDPath: filepath.Join(dir, "host_id"),
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	registerServerAPIs(srv, true)

	data, err := os.ReadFile("../../mac/Sources/AtelierKit/Provider/provider-register.json")
	if err != nil {
		t.Fatalf("reading provider-register.json: %v", err)
	}
	_, methods, err := server.ParseProviderRegistration(data)
	if err != nil {
		t.Fatalf("ParseProviderRegistration: %v", err)
	}
	for _, m := range methods {
		if err := srv.Registry().Add(m); err != nil {
			t.Fatalf("adding provider method %s: %v", m.Name, err)
		}
	}
	return srv.Registry().StaticCatalog()
}

func renderSurface(t *testing.T) string {
	t.Helper()
	catalog := fullCatalog(t)
	root := newRootCmd(nil)

	byNS := map[string][]rpc.MethodDoc{}
	for _, m := range catalog.Methods {
		ns, _, _ := strings.Cut(m.Name, ".")
		byNS[ns] = append(byNS[ns], m)
	}
	namespaces := make([]string, 0, len(byNS))
	for ns := range byNS {
		namespaces = append(namespaces, ns)
	}
	sort.Strings(namespaces)

	var b strings.Builder
	b.WriteString("# Atelier API & CLI Surface\n\n")
	b.WriteString("> Generated from `cmd/atelier`, `internal/`, and `mac/Sources/AtelierKit/Provider/provider-register.json`.\n")
	b.WriteString("> Do not edit by hand — run `mise run core:surface` to update. See [conventions.md](conventions.md) for design rules.\n\n")
	fmt.Fprintf(&b, "API revision: `%d` (min supported: `%d`) · Namespaces: `%d` · Methods: `%d`\n\n",
		server.APIRevision, server.APIMinRevision, len(namespaces), len(catalog.Methods))

	// 1. Overview table: namespaces vs CLI coverage.
	b.WriteString("## Namespace overview\n\n")
	b.WriteString("| Namespace | Methods | Capability | CLI surface |\n")
	b.WriteString("| --- | --- | --- | --- |\n")
	for _, ns := range namespaces {
		methods := byNS[ns]
		capLabel := namespaceCapability(methods)
		cliLabel := namespaceCLI[ns]
		if cliLabel == "" {
			cliLabel = "`atelier api call`"
		}
		fmt.Fprintf(&b, "| [`%s.*`](#%s) | %d | %s | %s |\n", ns, ns, len(methods), capLabel, cliLabel)
	}

	// 2. CLI command tree.
	b.WriteString("\n## CLI command tree\n\n")
	b.WriteString("Persistent root flags (accepted before or after the subcommand): ")
	b.WriteString(formatPersistentFlags(root))
	b.WriteString(". Local-only commands (`setup`, `os`, `version`, `server`, `doctor`, `skill`) ignore or refuse `-H`.\n\n")
	b.WriteString("```text\n")
	b.WriteString(renderCLITree(root))
	b.WriteString("```\n")

	// 3. API methods by namespace.
	b.WriteString("\n## RPC API\n\n")
	b.WriteString("Transport: JSON-RPC 2.0 over `POST /rpc` and `GET /ws` (`server.sock` locally, `tailnet://:8443` for peers). ")
	b.WriteString("All JSON fields are `snake_case`; unknown params are rejected with `bad_request`. ")
	b.WriteString("`op` denotes an async `op.Snapshot` (wait with `op.wait` or `atelier op wait`). ")
	b.WriteString("Full JSON Schemas and examples: `atelier api describe <method>` or `GET /llms.txt`.\n")

	for _, ns := range namespaces {
		methods := byNS[ns]
		fmt.Fprintf(&b, "\n### `%s.*`\n\n", ns)
		fmt.Fprintf(&b, "Capability: %s · CLI: %s\n\n", namespaceCapability(methods), namespaceCLI[ns])
		b.WriteString("| Method | Safety | Params → Result | Summary |\n")
		b.WriteString("| --- | --- | --- | --- |\n")
		for _, m := range methods {
			sig := fmt.Sprintf("`%s` → `%s`", compactParams(m.Params), compactResult(m.Result))
			fmt.Fprintf(&b, "| `%s` | `%s` | %s | %s |\n",
				m.Name, m.Safety, escapeTable(sig), escapeTable(m.Summary))
		}
	}

	// 4. Error codes and CLI exit codes.
	b.WriteString("\n## Error codes & CLI exit codes\n\n")
	b.WriteString("| `error.data.code` | JSON-RPC | CLI exit | Meaning |\n")
	b.WriteString("| --- | --- | --- | --- |\n")
	for _, e := range catalog.ErrorCodes {
		fmt.Fprintf(&b, "| `%s` | `%d` | `%d` | %s |\n", e.Code, e.RPCCode, exitCode(e.Code), escapeTable(e.Meaning))
	}

	b.WriteString("\n`atelier op wait` and `atelier op logs -f` exit codes:\n\n")
	b.WriteString("| Op `state` | CLI exit | Meaning |\n")
	b.WriteString("| --- | --- | --- |\n")
	for _, e := range opExits {
		fmt.Fprintf(&b, "| `%s` | `%d` | %s |\n", e.state, e.exit, escapeTable(e.advice))
	}

	return b.String()
}

func formatPersistentFlags(root *cobra.Command) string {
	var parts []string
	root.PersistentFlags().VisitAll(func(f *pflag.Flag) {
		if f.Hidden || f.Name == "help" {
			return
		}
		name := "--" + f.Name
		if f.Shorthand != "" {
			name = "-" + f.Shorthand + "/" + name
		}
		if f.DefValue != "" && f.DefValue != "false" {
			parts = append(parts, fmt.Sprintf("`%s` (default `%s`)", name, f.DefValue))
		} else {
			parts = append(parts, fmt.Sprintf("`%s`", name))
		}
	})
	return strings.Join(parts, ", ")
}

type cliRow struct {
	left  string
	short string
}

func renderCLITree(root *cobra.Command) string {
	var rows []cliRow
	var walk func(cmd *cobra.Command, depth int)
	walk = func(cmd *cobra.Command, depth int) {
		if cmd.Hidden {
			return
		}
		left := strings.Repeat("  ", depth) + cmd.Use
		if extra := unlistedLocalFlags(cmd); len(extra) > 0 {
			left += " [" + strings.Join(extra, ", ") + "]"
		}
		rows = append(rows, cliRow{left: left, short: cmd.Short})
		for _, sub := range cmd.Commands() {
			walk(sub, depth+1)
		}
	}
	walk(root, 0)

	width := 0
	for _, r := range rows {
		width = max(width, len(r.left))
	}
	var b strings.Builder
	for _, r := range rows {
		fmt.Fprintf(&b, "%-*s  %s\n", width, r.left, r.short)
	}
	return b.String()
}

// unlistedLocalFlags returns visible local flags whose names aren't already
// shown in cmd.Use, so every public flag appears in the CLI tree.
func unlistedLocalFlags(cmd *cobra.Command) []string {
	var extra []string
	cmd.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) {
		if f.Hidden || f.Name == "help" {
			return
		}
		long := "--" + f.Name
		short := ""
		if f.Shorthand != "" {
			short = "-" + f.Shorthand
		}
		if strings.Contains(cmd.Use, long) || (short != "" && strings.Contains(cmd.Use, short)) {
			return
		}
		if short != "" {
			extra = append(extra, short+"/"+long)
		} else {
			extra = append(extra, long)
		}
	})
	return extra
}

func namespaceCapability(methods []rpc.MethodDoc) string {
	var caps []string
	for _, m := range methods {
		c := normalizeCapability(m.Capability)
		if !slices.Contains(caps, c) {
			caps = append(caps, c)
		}
	}
	return strings.Join(caps, ", ")
}

func normalizeCapability(cap string) string {
	switch cap {
	case "":
		return "always"
	case "systemd", "launchd":
		return "`systemd` / `launchd`"
	default:
		return "`" + cap + "`"
	}
}

func isOpSnapshot(s *rpc.Schema) bool {
	if s == nil || s.Type != "object" {
		return false
	}
	for _, k := range []string{"op_id", "kind", "state", "started_at"} {
		if !slices.Contains(s.Required, k) {
			return false
		}
	}
	return true
}

func compactParams(s *rpc.Schema) string {
	return compactObject(s, true)
}

func compactResult(s *rpc.Schema) string {
	if isOpSnapshot(s) {
		return "op"
	}
	return compactObject(s, false)
}

func compactObject(s *rpc.Schema, withTypes bool) string {
	if s == nil || s.Type == "" {
		return "any"
	}
	if s.Type != "object" {
		return compactType(s)
	}
	if len(s.Properties) == 0 {
		if extra, ok := s.AdditionalProperties.(*rpc.Schema); ok {
			return "map<" + compactType(extra) + ">"
		}
		return "{}"
	}

	reqSet := map[string]bool{}
	for _, r := range s.Required {
		reqSet[r] = true
	}
	var reqNames, optNames []string
	for name := range s.Properties {
		if reqSet[name] {
			reqNames = append(reqNames, name)
		} else {
			optNames = append(optNames, name)
		}
	}
	sort.Strings(reqNames)
	sort.Strings(optNames)
	ordered := append(reqNames, optNames...)

	parts := make([]string, 0, len(ordered))
	for _, name := range ordered {
		prop := s.Properties[name]
		opt := ""
		if !reqSet[name] {
			opt = "?"
		}
		if withTypes {
			parts = append(parts, fmt.Sprintf("%s%s: %s", name, opt, compactType(prop)))
		} else {
			suffix := ""
			switch prop.Type {
			case "array":
				suffix = "[]"
			case "object":
				suffix = "{}"
			}
			parts = append(parts, name+suffix+opt)
		}
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

func compactType(s *rpc.Schema) string {
	if s == nil || s.Type == "" {
		return "any"
	}
	switch s.Type {
	case "string":
		if s.Format == "date-time" {
			return "time"
		}
		return "str"
	case "integer":
		return "int"
	case "number":
		return "num"
	case "boolean":
		return "bool"
	case "array":
		if s.Items == nil {
			return "any[]"
		}
		return compactType(s.Items) + "[]"
	case "object":
		if extra, ok := s.AdditionalProperties.(*rpc.Schema); ok {
			return "map<" + compactType(extra) + ">"
		}
		return "obj"
	default:
		return s.Type
	}
}

func escapeTable(s string) string {
	return strings.ReplaceAll(s, "|", `\|`)
}
