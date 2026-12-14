package main

import (
	"context"
	"flag"
	"fmt"
	"math"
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

	"github.com/jeremytondo/atelier/internal/job"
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
	"fleet":    "`atelier fleet`, `atelier api call fleet.call` for the local relay",
	"help":     "`atelier api list`, `atelier api describe`",
	"host":     "`atelier version`, `atelier api call`",
	"mac":      "`atelier mac` (connected Atelier.app)",
	"mise":     "`atelier tools`",
	"job":      "`atelier job`",
	"os":       "`atelier os` (selected server through `os.*`, `--direct` for local bootc recovery)",
	"provider": "local `/ws` only (providers like `Atelier.app`)",
	"rex":      "`atelier api call`",
	"server":   "`atelier status`, `atelier whoami`",
	"service":  "`atelier service`",
	"t3":       "`atelier api call`",
}

// refusesJSON lists the leaf commands whose output is plain text, so they
// refuse --json with bad_request rather than print something else
// (TestPlainTextRefusesJSON). Every other leaf command names [--json] in its
// usage. Every command group, and atelier itself, refuses it too when run
// without a subcommand, since all it prints is its help. Rendered into
// docs/surface.md.
var refusesJSON = []string{
	"setup", "server logs", "skill show",
	"help", "completion bash", "completion zsh", "completion fish", "completion powershell",
}

// guideLocalCommands are top-level CLI commands meant for humans setting up or
// inspecting this machine directly, rather than agents driving the API, and
// Cobra's own help and completion.
var guideLocalCommands = map[string]bool{
	"setup":      true,
	"doctor":     true,
	"help":       true,
	"completion": true,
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

func TestSurfaceAccess(t *testing.T) {
	surface := renderSurface(t)
	for _, row := range []string{
		"| All other methods | `admitted` | `post`, `websocket` |",
		"| `events.subscribe` | `admitted` | `websocket` |",
		"| `events.unsubscribe` | `admitted` | `websocket` |",
		"| `fleet.call` | `local_only` | `post`, `websocket` |",
		"| `provider.register` | `local_only` | `websocket` |",
		"| `provider.unregister` | `local_only` | `websocket` |",
	} {
		if !strings.Contains(surface, "\n"+row+"\n") {
			t.Errorf("missing access row %q", row)
		}
	}
}

func TestSurfaceInvariants(t *testing.T) {
	catalog := fullCatalog(t)
	root := newRootCmd(nil)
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
		// A new job starter must opt in to all three parts of revision 8.
		starts := m.Safety == rpc.Mutating && m.Result != nil && m.Result.Properties["job_id"] != nil && m.Name != "job.cancel" && m.Name != "service.logs"
		if starts != job.StartsChange(m.Name) || starts != slices.Contains(m.Notes, rpc.RevisionNote) {
			t.Errorf("%s: job acceptance, registration and revision checks disagree", m.Name)
		}
		if starts {
			for _, ex := range m.Examples {
				if !job.ValidAcceptance(ex.Result, m.Name, "") {
					t.Errorf("%s: invalid job acceptance example %s", m.Name, ex.Result)
				}
			}
			path := strings.Split(strings.Replace(m.Name, "mise.", "tools.", 1), ".")
			cmd, rest, err := root.Find(path)
			if err != nil || len(rest) != 0 || cmd.Flags().Lookup("no-wait") == nil {
				t.Errorf("%s: missing --no-wait command", m.Name)
			}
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
					t.Errorf("CLI parent command %q must set RunE (e.g. g.group) or Args so unknown subcommands aren't silently ignored", cmd.CommandPath())
				}
			} else {
				if cmd.Args == nil {
					t.Errorf("CLI leaf command %q must explicitly set Args", cmd.CommandPath())
				}
				refuses := slices.Contains(refusesJSON, strings.TrimPrefix(cmd.CommandPath(), "atelier "))
				switch names := strings.Contains(cmd.Use, "[--json]"); {
				case refuses && names:
					t.Errorf("CLI command %q refuses --json (refusesJSON), so it can't name [--json] in its usage", cmd.CommandPath())
				case !refuses && !names:
					t.Errorf("CLI command %q must name [--json] in its usage, or be listed in refusesJSON, so --json is never quietly ignored", cmd.CommandPath())
				}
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

	// Every refusesJSON entry is a real leaf command.
	for _, path := range refusesJSON {
		cmd, _, err := root.Find(strings.Fields(path))
		if err != nil || cmd == root || cmd.CommandPath() != "atelier "+path || cmd.HasSubCommands() {
			t.Errorf("refusesJSON names %q, which isn't a leaf command", path)
		}
	}

	// Verify local-only command lists name real commands, and any
	// top-level command not attached to globalFlags is accounted for.
	for _, name := range localOnly {
		if cmd, _, err := root.Find(strings.Fields(name)); err != nil || cmd.CommandPath() != "atelier "+name {
			t.Errorf("localOnly names %q, which isn't a command", name)
		}
	}
	for _, sub := range root.Commands() {
		if sub.Hidden {
			continue
		}
		name := sub.Name()
		if sub.Annotations[apiErrors] == "" && !slices.Contains(localOnly, name) {
			t.Errorf("top-level command %q isn't attached to globalFlags; if it works on this machine only, add it to localOnly", name)
		}
	}

	// Agent guide coverage: every top-level command and API namespace should
	// either be documented in skill/guide.md or explicitly excluded.
	text := guide()
	for _, sub := range root.Commands() {
		if sub.Hidden || guideLocalCommands[sub.Name()] {
			continue
		}
		cmdRe := regexp.MustCompile(`\batelier\s+(?:-S\s+\S+\s+)?` + regexp.QuoteMeta(sub.Name()) + `\b`)
		if !cmdRe.MatchString(text) {
			t.Errorf("top-level command %q isn't mentioned in cmd/atelier/skill/guide.md (document it there or add it to guideLocalCommands)", sub.Name())
		}
	}
	for ns := range seenNS {
		nsRe := regexp.MustCompile(`(?:\b` + regexp.QuoteMeta(ns) + `\.[a-z_*]|\batelier\s+` + regexp.QuoteMeta(ns) + `\b)`)
		if !nsRe.MatchString(text) {
			t.Errorf("API namespace %q isn't mentioned in cmd/atelier/skill/guide.md", ns)
		}
	}
}

func fullCatalog(t *testing.T) rpc.Reference {
	t.Helper()
	dir := t.TempDir()
	srv, err := server.New(server.Config{
		SocketPath: filepath.Join(dir, "server.sock"),
		HostIDPath: filepath.Join(dir, "host_id"),
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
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

	byNS := map[string][]rpc.MethodDefinition{}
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
	b.WriteString("> Do not edit by hand — run `mise run core:surface` to update.\n\n")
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
			cliLabel = "?"
		}
		fmt.Fprintf(&b, "| [`%s.*`](#%s) | %d | %s | %s |\n", ns, ns, len(methods), capLabel, cliLabel)
	}

	// 2. CLI command tree.
	b.WriteString("\n## CLI command tree\n\n")
	b.WriteString("Persistent root flags (accepted before or after the subcommand): ")
	b.WriteString(formatPersistentFlags(root))
	b.WriteString(". Choose one server with `-S` or `--server`. Without a flag the CLI uses `$ATELIER_SERVER`, then `local`. A blank flag value is an error. A failed connection never falls back to local.\n\n")
	fmt.Fprintf(&b, "Use `-S local` to override a configured peer. These commands reject any other selection with `bad_request`: %s.\n\n",
		formatCodeList(localOnly))
	fmt.Fprintf(&b, "Plain-text commands, which refuse `--json` with `bad_request`: %s, and every command group, `atelier` included, run without a subcommand. The `--help` flag still shows help with `--json`, since help was asked for.\n\n",
		formatCodeList(refusesJSON))
	b.WriteString("```text\n")
	b.WriteString(renderCLITree(root))
	b.WriteString("```\n")

	// 3. API methods by namespace.
	b.WriteString("\n## RPC API\n\n")
	b.WriteString("Transport: JSON-RPC 2.0 over `POST /rpc` and `GET /ws` (`server.sock` locally; plain HTTP over WireGuard on `:8443`, reached as `http://<host>.<tailnet>.ts.net:8443` or `-S <host>`). ")
	b.WriteString("All JSON fields are `snake_case`; unknown params are rejected with `bad_request`. ")
	b.WriteString("`job` denotes an async `job.Snapshot` (wait with `job.wait` or `atelier job wait`). ")
	b.WriteString("Full JSON Schemas and examples: `atelier api describe <method>` or `GET /llms.txt`.\n\n")
	var changes []string
	for _, m := range catalog.Methods {
		if job.StartsChange(m.Name) {
			changes = append(changes, m.Name)
		}
	}
	fmt.Fprintf(&b, "Independent clients must check `server.status` and send `%s: %d` on each `POST /rpc` or the `GET /ws` handshake for %s, including through `fleet.call`. The CLI supplies this header. Missing or incompatible declarations return `not_supported` before dispatch. Reads and discovery remain available. Discovery marks affected methods with `unavailable_reason=incompatible_revision`.\n\n", rpc.RevisionHeader, rpc.APIRevision, formatCodeList(changes))
	b.WriteString("`atelier job wait` and `job.wait` default to 30s. Use `timeout=0s` to check once. CLI text includes the job and host IDs. With `--json` the CLI returns the RPC result, including `done=false` on expiry (exit 10). The CLI retries only job reads on the same host, for up to 2m per outage or 15m for OS commands requesting a reboot, within the original wait. Log followers allow 2m per outage. A lost change reply can leave acceptance unknown, including through `fleet.call`. Check the destination's history and current state before any further change. See [job recovery](jobs.md) and [revision 7 migration](setup.md#upgrade-a-revision-7-server).\n\n")
	b.WriteString("This reference lists requirements. `admitted` includes local callers and admitted peers. `local_only` requires `server.sock`. Safety describes effects and grants no access. ")
	b.WriteString("`atelier api list --json` returns the full `help.all` object with `methods[]` and `error_codes[]`. A notification-only VM sees only the revision range, help and a connected admitted `mac.notify`, which also requires the revision header for that grant. Check live availability with `atelier api list` or `GET /api/help` for `post` (POST /rpc), or call `help.all` on a `websocket` (GET /ws) for that session. ")
	b.WriteString("Dispatch checks access, transport and live capability again. Runtime checks such as Mac Accessibility permission can still fail.\n")

	b.WriteString("\n| Method | Access | Transports |\n")
	b.WriteString("| --- | --- | --- |\n")
	defaultTransports := []string{"post", "websocket"}
	for _, m := range catalog.Methods {
		if m.Access == "admitted" && slices.Equal(m.Transports, defaultTransports) {
			continue
		}
		fmt.Fprintf(&b, "| `%s` | `%s` | %s |\n", m.Name, m.Access, formatCodeList(m.Transports))
	}
	fmt.Fprintf(&b, "| All other methods | `admitted` | %s |\n", formatCodeList(defaultTransports))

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

	b.WriteString("\n`atelier job wait` and `atelier job logs -f` exit codes:\n\n")
	b.WriteString("| Job `state` | CLI exit | Meaning |\n")
	b.WriteString("| --- | --- | --- |\n")
	for _, e := range jobExits {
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
// shown as whole tokens in cmd.Use, so every public flag appears in the CLI
// tree along with its value placeholder.
func unlistedLocalFlags(cmd *cobra.Command) []string {
	tokens := useTokens(cmd.Use)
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
		if tokens[long] || (short != "" && tokens[short]) {
			return
		}
		label := long
		if short != "" {
			label = short + "/" + long
		}
		if valName, _ := pflag.UnquoteUsage(f); valName != "" {
			label += " " + valName
		}
		extra = append(extra, label)
	})
	return extra
}

func useTokens(use string) map[string]bool {
	tokens := map[string]bool{}
	for _, tok := range strings.FieldsFunc(use, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '[' || r == ']' || r == '|' || r == '=' || r == ','
	}) {
		tokens[tok] = true
	}
	return tokens
}

func formatCodeList(items []string) string {
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = "`" + item + "`"
	}
	return strings.Join(out, ", ")
}

func namespaceCapability(methods []rpc.MethodDefinition) string {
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
		return "none"
	case "systemd", "launchd":
		return "`systemd` / `launchd`"
	default:
		return "`" + cap + "`"
	}
}

func isJobSnapshot(s *rpc.Schema) bool {
	if s == nil || s.Type != "object" {
		return false
	}
	for _, k := range []string{"job_id", "kind", "state", "started_at"} {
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
	if isJobSnapshot(s) {
		return "job"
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
	var choices []string
	choiceSet := map[string]bool{}
	for _, branch := range s.OneOf {
		name := branch.Required[0]
		choiceSet[name] = true
		choices = append(choices, name+": "+compactType(s.Properties[name]))
	}
	var reqNames, optNames []string
	for name := range s.Properties {
		if choiceSet[name] {
			continue
		}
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
	if len(choices) > 0 {
		parts = append(parts, "exactly one of ("+strings.Join(choices, ", ")+")")
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

func compactType(s *rpc.Schema) string {
	if s == nil || s.Type == "" {
		return "any"
	}
	switch s.Type {
	case "string":
		if len(s.Enum) > 0 {
			return strings.Join(s.Enum, " | ")
		}
		if s.Format == "date-time" {
			return "time"
		}
		return "str"
	case "integer":
		switch {
		case s.Minimum != nil && *s.Minimum == 1 && s.Maximum != nil && *s.Maximum == math.MaxInt64:
			return "positive int64"
		case s.Minimum != nil && s.Maximum != nil:
			return fmt.Sprintf("int[%d..%d]", *s.Minimum, *s.Maximum)
		case s.Minimum != nil:
			return fmt.Sprintf("int >= %d", *s.Minimum)
		case s.Maximum != nil:
			return fmt.Sprintf("int <= %d", *s.Maximum)
		}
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
