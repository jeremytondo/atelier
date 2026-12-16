package main

import (
	"context"
	"flag"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/service"
)

var updateSurface = flag.Bool("update", false, "rewrite the generated CLI and API reference")

// refusesJSON lists the leaf commands whose output is plain text, so they
// refuse --json with bad_request rather than print something else
// (TestPlainTextRefusesJSON). Every other leaf command names [--json] in its
// usage. Every command group, and atelier itself, refuses it too when run
// without a subcommand, since all it prints is its help.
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
	for name, got := range renderSurface(t) {
		path := filepath.Join("../../docs", name)
		if *updateSurface {
			if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
				t.Fatalf("writing %s: %v", path, err)
			}
			continue
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("reading %s (run `mise run core:surface` to generate it): %v", path, err)
			continue
		}
		if diff := cmp.Diff(string(want), got); diff != "" {
			t.Errorf("docs/%s is out of date; run `mise run core:surface` to update it (-committed +generated):\n%s", name, diff)
		}
	}
}

func TestSurfaceAccess(t *testing.T) {
	pages := renderSurface(t)
	for name, want := range map[string]string{
		"events.subscribe":    "`admitted` · `websocket`",
		"events.unsubscribe":  "`admitted` · `websocket`",
		"fleet.call":          "`local_only` · `post`, `websocket`",
		"provider.register":   "`local_only` · `websocket`",
		"provider.unregister": "`local_only` · `websocket`",
		"server.status":       "`admitted` · `post`, `websocket`",
	} {
		_, rest, _ := strings.Cut(pages["api.md"], "### `"+name+"`\n")
		section, _, _ := strings.Cut(rest, "\n##")
		if !strings.Contains(section, want) {
			t.Errorf("%s missing access and transports %s", name, want)
		}
	}
	for _, param := range []string{"guard", "follow"} {
		row := "| `" + param + "` |"
		if strings.Contains(pages["cli.md"], row) || !strings.Contains(pages["api.md"], row) {
			t.Errorf("%s should only appear in RPC parameter tables", param)
		}
	}
}

func TestSurfaceFollowsRegistrations(t *testing.T) {
	// A new namespace, an unrelated CLI name and a generic-only method
	// should all be discoverable without a second mapping in the generator.
	root := newRootCmd(nil)
	catalog := fullCatalog(t)
	method := rpc.MethodDefinition{
		Name: "sample.inspect", Summary: "Inspect a sample.", Safety: rpc.ReadOnly,
		Access: "admitted", Transports: []string{"post"},
		Params: rpc.SchemaFor[struct {
			Body string `json:"body" doc:"Sample content."`
		}](),
		Result: rpc.SchemaFor[struct{}](),
	}
	group := &cobra.Command{Use: "samples"}
	group.AddCommand(methodCommand{Method: method, Example: "atelier samples inspect body=test"}.command(&globalFlags{}))
	root.AddCommand(group)
	catalog.Methods = append(catalog.Methods, method)
	method.Name = "sample.read"
	catalog.Methods = append(catalog.Methods, method)
	method.Name = "stream.watch"
	method.Transports = []string{"websocket"}
	catalog.Methods = append(catalog.Methods, method)

	pages := renderReference(t, root, catalog)
	for file, want := range map[string][]string{
		"reference.md": {
			"[`sample.*`](api.md#sample) | 2 | [`atelier samples`](cli.md#atelier-samples), [`atelier api call`](cli.md#atelier-api-call)",
			"[`stream.*`](api.md#stream) | 1 | — |",
		},
		"cli.md": {"atelier samples inspect body=test", "Sample content.", "[`sample.inspect`](api.md#sampleinspect)"},
		"api.md": {"Sample content.", "[`atelier samples inspect`](cli.md#atelier-samples-inspect)"},
	} {
		for _, part := range want {
			if !strings.Contains(pages[file], part) {
				t.Errorf("%s missing %q", file, part)
			}
		}
	}
}

// TestSurface checks that the files on disk match the generator. Check links
// in both directions between those files and the handwritten docs here.
func TestSurfaceLinks(t *testing.T) {
	repo := os.DirFS("../..")
	pages := map[string]string{}
	// Limit discovery to documentation directories so local build products
	// and their dependencies never become test inputs.
	fence := regexp.MustCompile("(?ms)^ *```.*?^ *``` *$")
	for _, dir := range []string{".", "docs", "cmd/atelier/skill", "mac", "mac/docs", "os"} {
		files, err := fs.Glob(repo, path.Join(dir, "*.md"))
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			data, err := fs.ReadFile(repo, file)
			if err != nil {
				t.Fatal(err)
			}
			pages[file] = fence.ReplaceAllString(string(data), "")
		}
	}

	// Atelier uses ATX headings and relative inline links.
	anchors := map[string]bool{}
	heading := regexp.MustCompile(`(?m)^#+ (.+)$`)
	punctuation := regexp.MustCompile(`[^a-z0-9 _-]`)
	for page, text := range pages {
		for _, match := range heading.FindAllStringSubmatch(text, -1) {
			slug := punctuation.ReplaceAllString(strings.ToLower(match[1]), "")
			key := page + "#" + strings.ReplaceAll(slug, " ", "-")
			if anchors[key] {
				t.Errorf("duplicate reference anchor %s", key)
			}
			anchors[key] = true
		}
	}
	link := regexp.MustCompile(`\]\(([^)]+)\)`)
	for page, text := range pages {
		for _, match := range link.FindAllStringSubmatch(text, -1) {
			file, fragment, _ := strings.Cut(match[1], "#")
			if strings.Contains(file, ":") {
				continue // External URL.
			}
			target := page
			if file != "" {
				target = path.Join(path.Dir(page), file)
			}
			if _, err := fs.Stat(repo, target); err != nil {
				t.Errorf("%s links to %s: %v", page, match[1], err)
			} else if fragment != "" && strings.HasSuffix(target, ".md") && !anchors[target+"#"+fragment] {
				t.Errorf("%s links to missing heading %s", page, match[1])
			}
		}
	}
}

func TestSurfaceInvariants(t *testing.T) {
	catalog := fullCatalog(t)
	root := newRootCmd(nil)
	seenNS := map[string]bool{}
	needNoWait := map[string]bool{}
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
			needNoWait[m.Name] = true
		}
		if len(m.Examples) == 0 {
			t.Errorf("method %s: must define at least one example", m.Name)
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
		if cmd.Flags().Lookup("no-wait") != nil {
			for _, name := range strings.Fields(cmd.Annotations[rpcMethod]) {
				delete(needNoWait, name)
			}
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
	for name := range needNoWait {
		t.Errorf("%s: missing --no-wait command", name)
	}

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
		cmdRe := regexp.MustCompile(`\batelier\s+(?:--host\s+\S+\s+)?` + regexp.QuoteMeta(sub.Name()) + `\b`)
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
	t.Setenv("HOME", dir)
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

const generated = "<!-- Generated by mise run core:surface. Do not edit by hand. -->\n\n"

// Index the offline catalog once. The CLI pass also records the reverse
// links for methods exposed by one or more commands.
type surface struct {
	namespaces []string
	byNS       map[string][]rpc.MethodDefinition
	methods    map[string]rpc.MethodDefinition
	commands   map[string][]*cobra.Command
	generic    map[string]*cobra.Command
}

func renderSurface(t *testing.T) map[string]string {
	t.Helper()
	return renderReference(t, newRootCmd(nil), fullCatalog(t))
}

func renderReference(t *testing.T, root *cobra.Command, catalog rpc.Reference) map[string]string {
	t.Helper()
	ref := surface{
		byNS:     make(map[string][]rpc.MethodDefinition),
		methods:  make(map[string]rpc.MethodDefinition),
		commands: make(map[string][]*cobra.Command),
		generic:  make(map[string]*cobra.Command),
	}
	for _, m := range catalog.Methods {
		ns, _, _ := strings.Cut(m.Name, ".")
		ref.byNS[ns] = append(ref.byNS[ns], m)
		ref.methods[m.Name] = m
	}
	ref.namespaces = slices.Sorted(maps.Keys(ref.byNS))
	cli := ref.renderCLI(t, root)
	return map[string]string{
		"reference.md": ref.renderIndex(),
		"cli.md":       cli,
		"api.md":       ref.renderAPI(catalog.ErrorCodes),
	}
}

// Fall back to a generic call only when the method supports its transport.
func (ref surface) callers(m rpc.MethodDefinition) []*cobra.Command {
	if cmds := ref.commands[m.Name]; len(cmds) > 0 {
		return cmds
	}
	for _, transport := range m.Transports {
		if cmd := ref.generic[transport]; cmd != nil {
			return []*cobra.Command{cmd}
		}
	}
	return nil
}

func (ref surface) renderIndex() string {
	var b strings.Builder
	b.WriteString(generated + "# Atelier reference\n\n")
	b.WriteString("[CLI commands](cli.md) · [Global flags](cli.md#global-flags) · [Exit codes](cli.md#exit-codes)\n\n")
	b.WriteString("[RPC methods](api.md) · [API revision](api.md#api-revision) · [Error codes](api.md#error-codes)\n\n")
	fmt.Fprintf(&b, "## %d methods in %d namespaces\n\n", len(ref.methods), len(ref.namespaces))
	b.WriteString("| RPC namespace | Methods | CLI entry points |\n| --- | ---: | --- |\n")
	for _, ns := range ref.namespaces {
		var entries []string
		for _, m := range ref.byNS[ns] {
			for _, cmd := range ref.callers(m) {
				// Collapse families of schema-backed commands to their top-level group.
				if _, ok := cmd.Annotations[rpcArguments]; ok {
					for cmd.HasParent() && cmd.Parent() != cmd.Root() {
						cmd = cmd.Parent()
					}
				}
				link := commandLink(cmd.CommandPath())
				if !slices.Contains(entries, link) {
					entries = append(entries, link)
				}
			}
		}
		if len(entries) == 0 {
			entries = append(entries, "—")
		}
		fmt.Fprintf(&b, "| [`%s.*`](api.md#%s) | %d | %s |\n", ns, ns, len(ref.byNS[ns]), strings.Join(entries, ", "))
	}
	b.WriteString("\n[Setup](setup.md) · [Architecture and trust](architecture.md) · [Job recovery](setup.md#job-recovery)\n")
	return b.String()
}

func commandLink(path string) string {
	return fmt.Sprintf("[`%s`](cli.md#%s)", path, strings.ReplaceAll(path, " ", "-"))
}

func methodLink(name string) string {
	return fmt.Sprintf("[`%s`](api.md#%s)", name, strings.ReplaceAll(name, ".", ""))
}

func (ref surface) renderCLI(t *testing.T, root *cobra.Command) string {
	var b strings.Builder
	b.WriteString(generated + "# Atelier CLI\n\n[Reference](reference.md) · [Global flags](#global-flags) · [Exit codes](#exit-codes) · [RPC methods](api.md)\n\n")
	fmt.Fprintf(&b, "`%s` · %s\n\n", root.Use, root.Short)
	b.WriteString("| Command | Description |\n| --- | --- |\n")
	for _, sub := range root.Commands() {
		if !sub.Hidden {
			fmt.Fprintf(&b, "| %s | %s |\n", commandLink(sub.CommandPath()), escapeTable(sub.Short))
		}
	}
	b.WriteString("\n## Global flags\n")
	writeFlags(&b, root.PersistentFlags())
	fmt.Fprintf(&b, "\n**Local only** %s\n", formatCodeList(localOnly))
	for _, sub := range root.Commands() {
		ref.writeCommand(t, &b, sub, "##")
	}
	b.WriteString("\n## Exit codes\n\n[RPC errors](api.md#error-codes) · [Job recovery](setup.md#job-recovery)\n\n")
	b.WriteString("| Job state | Exit | Meaning |\n| --- | --- | --- |\n")
	for _, e := range jobExits {
		fmt.Fprintf(&b, "| `%s` | `%d` | %s |\n", e.state, e.exit, escapeTable(e.advice))
	}
	return b.String()
}

func (ref surface) writeCommand(t *testing.T, b *strings.Builder, cmd *cobra.Command, level string) {
	if cmd.Hidden {
		return
	}
	path := cmd.CommandPath()
	fmt.Fprintf(b, "\n%s `%s`\n\n%s\n", level, path, cmd.Short)
	if cmd.HasSubCommands() {
		var links []string
		for _, sub := range cmd.Commands() {
			if !sub.Hidden {
				links = append(links, fmt.Sprintf("[`%s`](#%s)", sub.Name(), strings.ReplaceAll(sub.CommandPath(), " ", "-")))
			}
		}
		fmt.Fprintf(b, "\n%s\n", strings.Join(links, " · "))
	} else if cmd.Use != cmd.Name() {
		fmt.Fprintf(b, "\n**Usage** `%s %s`\n", cmd.Parent().CommandPath(), cmd.Use)
	}
	if !cmd.HasSubCommands() && !strings.Contains(cmd.Use, "[--json]") {
		b.WriteString("\n**Plain text only**\n")
	}
	if example := cmd.Example; example != "" {
		fmt.Fprintf(b, "\n```sh\n%s\n```\n", strings.ReplaceAll(strings.TrimSpace(example), "\n  ", "\n"))
	}
	if transport := cmd.Annotations[rpcTransport]; transport != "" {
		ref.generic[transport] = cmd
	}
	var links []string
	for i, name := range strings.Fields(cmd.Annotations[rpcMethod]) {
		m, ok := ref.methods[name]
		if !ok {
			t.Fatalf("%s refers to missing method %s", path, name)
		}
		links = append(links, methodLink(name))
		ref.commands[name] = append(ref.commands[name], cmd)
		if i != 0 {
			continue
		}
		keys := strings.Fields(cmd.Annotations[rpcArguments])
		for _, key := range keys {
			if m.Params.Properties[key] == nil {
				t.Fatalf("%s argument %s is missing from %s", path, key, name)
			}
		}
		if m.Access == "local_only" {
			b.WriteString("\n**Local only**\n")
		}
		writeParams(b, m.Params, keys, "Argument")
	}
	writeFlags(b, cmd.LocalFlags())
	if len(links) > 0 {
		fmt.Fprintf(b, "\n**Related RPC** %s\n", strings.Join(links, ", "))
	}
	for _, sub := range cmd.Commands() {
		ref.writeCommand(t, b, sub, level+"#")
	}
}

func writeFlags(b *strings.Builder, flags *pflag.FlagSet) {
	first := true
	flags.VisitAll(func(f *pflag.Flag) {
		if f.Hidden || f.Name == "help" {
			return
		}
		if first {
			b.WriteString("\n| Flag | Description |\n| --- | --- |\n")
			first = false
		}
		label := "`--" + f.Name + "`"
		if f.Shorthand != "" {
			label = "`-" + f.Shorthand + "`, " + label
		}
		value, usage := pflag.UnquoteUsage(f)
		if value != "" {
			label += " `" + value + "`"
		}
		switch f.DefValue {
		case "", "false", "[]":
		default:
			usage += " (default `" + f.DefValue + "`)"
		}
		fmt.Fprintf(b, "| %s | %s |\n", label, escapeTable(usage))
	})
}

func (ref surface) renderAPI(errors []rpc.ErrorCodeDoc) string {
	var b strings.Builder
	b.WriteString(generated + "# Atelier RPC API\n\n[Reference](reference.md) · [CLI commands](cli.md) · [API revision](#api-revision) · [Error codes](#error-codes)\n\n")
	var links []string
	for _, ns := range ref.namespaces {
		links = append(links, fmt.Sprintf("[`%s`](#%s)", ns, ns))
	}
	fmt.Fprintf(&b, "**Namespaces** %s\n", strings.Join(links, " · "))
	fmt.Fprintf(&b, "\n## API revision\n\n`%s: %d` · Minimum `%d`\n", rpc.RevisionHeader, rpc.APIRevision, rpc.APIMinRevision)
	var required []string
	for _, name := range slices.Sorted(maps.Keys(ref.methods)) {
		if slices.Contains(ref.methods[name].Notes, rpc.RevisionNote) {
			required = append(required, methodLink(name))
		}
	}
	if len(required) > 0 {
		fmt.Fprintf(&b, "\n**Revision required** %s\n\n%s\n", strings.Join(required, ", "), rpc.RevisionNote)
	}
	b.WriteString("\n[Transport and trust](architecture.md#transport--trust) · [Jobs and recovery](architecture.md#jobs-and-recovery)\n")
	snapshot := rpc.SchemaFor[job.Snapshot]()
	fmt.Fprintf(&b, "\n## Job snapshot\n\n**Result** %s\n", resultFields(snapshot))
	for _, ns := range ref.namespaces {
		fmt.Fprintf(&b, "\n## `%s`\n\n", ns)
		// Group nested names (such as mac.window.*) on their own line.
		var previous string
		for i, m := range ref.byNS[ns] {
			group := m.Name[:strings.LastIndexByte(m.Name, '.')]
			if i > 0 && previous != group {
				b.WriteString("\n")
			}
			if previous != group {
				b.WriteString("- ")
			} else {
				b.WriteString(" · ")
			}
			b.WriteString(methodLink(m.Name))
			previous = group
		}
		b.WriteString("\n")
		for _, m := range ref.byNS[ns] {
			fmt.Fprintf(&b, "\n### `%s`\n\n%s\n\n", m.Name, m.Summary)
			fmt.Fprintf(&b, "`%s` · `%s` · %s · **Capability** %s", m.Safety, m.Access, formatCodeList(m.Transports), normalizeCapability(m.Capability))
			if slices.Contains(m.Notes, rpc.RevisionNote) {
				b.WriteString(" · [**Revision required**](#api-revision)")
			}
			b.WriteString("\n")
			keys := slices.Sorted(maps.Keys(m.Params.Properties))
			if len(keys) == 0 {
				b.WriteString("\n**Parameters** None.\n")
			} else {
				writeParams(&b, m.Params, keys, "Parameter")
				// Leave large examples, such as provider registration, to api describe.
				for _, ex := range m.Examples {
					if len(ex.Params) > 2 && len(ex.Params) <= 120 {
						fmt.Fprintf(&b, "\n**Example params** `%s`\n", ex.Params)
						break
					}
				}
			}
			fmt.Fprintf(&b, "\n**Result** %s\n", methodResult(m.Result, snapshot))
			var links []string
			for _, cmd := range ref.callers(m) {
				links = append(links, commandLink(cmd.CommandPath()))
			}
			if len(links) > 0 {
				fmt.Fprintf(&b, "\n**CLI** %s\n", strings.Join(links, ", "))
			}
		}
	}
	b.WriteString("\n## Error codes\n\n[Job exit codes](cli.md#exit-codes)\n\n")
	b.WriteString("| `error.data.code` | JSON-RPC | CLI exit | Meaning |\n| --- | --- | --- | --- |\n")
	for _, e := range errors {
		fmt.Fprintf(&b, "| `%s` | `%d` | `%d` | %s |\n", e.Code, e.RPCCode, exitCode(e.Code), escapeTable(e.Meaning))
	}
	return b.String()
}

func writeParams(b *strings.Builder, s *rpc.Schema, keys []string, label string) {
	if len(keys) == 0 {
		return
	}
	const maxInlineChoices = 6
	var required, alternatives, optional []string
	for _, key := range keys {
		switch {
		case slices.Contains(s.Required, key):
			required = append(required, key)
		case isAlternative(s, key):
			alternatives = append(alternatives, key)
		default:
			optional = append(optional, key)
		}
	}
	if len(alternatives) > 0 {
		fmt.Fprintf(b, "\nSupply exactly one of %s.\n", formatCodeList(alternatives))
	}
	fmt.Fprintf(b, "\n| %s | Required | Type | Description |\n| --- | --- | --- | --- |\n", label)
	for _, key := range slices.Concat(required, alternatives, optional) {
		p := s.Properties[key]
		need := "No"
		if slices.Contains(required, key) {
			need = "Yes"
		} else if slices.Contains(alternatives, key) {
			need = "One of"
		}
		desc := p.Description
		if len(p.Enum) > maxInlineChoices {
			desc = strings.TrimSpace(desc + " See allowed values below.")
		} else if len(p.Enum) > 0 {
			desc = strings.TrimSpace(desc + " " + formatCodeList(p.Enum))
		}
		if desc == "" {
			desc = "—"
		}
		fmt.Fprintf(b, "| `%s` | %s | `%s` | %s |\n", key, need, fieldType(p), escapeTable(strings.ReplaceAll(desc, "<", "&lt;")))
	}
	for _, key := range keys {
		if values := s.Properties[key].Enum; len(values) > maxInlineChoices {
			fmt.Fprintf(b, "\n**Allowed values for `%s`** %s\n", key, formatCodeList(values))
		}
	}
}

// Share the snapshot field list only for results with that exact set of
// top-level fields. Extended results retain their own fields.
func methodResult(s, snapshot *rpc.Schema) string {
	if len(s.Properties) == len(snapshot.Properties) && slices.Equal(s.Required, snapshot.Required) {
		for key := range snapshot.Properties {
			if s.Properties[key] == nil {
				return resultFields(s)
			}
		}
		return "[Job snapshot](#job-snapshot)"
	}
	return resultFields(s)
}

func resultFields(s *rpc.Schema) string {
	if s.Type != "object" || len(s.Properties) == 0 {
		return "`" + fieldType(s) + "`"
	}
	var required, optional []string
	for _, key := range slices.Sorted(maps.Keys(s.Properties)) {
		name := key
		switch s.Properties[key].Type {
		case "array":
			name += "[]"
		case "object":
			name += "{}"
		}
		if slices.Contains(s.Required, key) {
			required = append(required, name)
		} else {
			optional = append(optional, name)
		}
	}
	result := formatCodeList(required)
	if len(optional) > 0 {
		result += "\n\n**Optional fields** " + formatCodeList(optional)
	}
	return result
}

func formatCodeList(items []string) string {
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = "`" + item + "`"
	}
	return strings.Join(out, ", ")
}

// The generated map covers both service managers regardless of the build host.
func normalizeCapability(cap string) string {
	if cap == "" {
		return "none"
	}
	var managers []string
	for _, platform := range []service.Platform{service.Linux, service.MacOS} {
		manager := service.Manager{Config: service.Config{Platform: platform}}
		managers = append(managers, manager.ServiceManager())
	}
	if slices.Contains(managers, cap) {
		return formatCodeList(managers)
	}
	return "`" + cap + "`"
}

func fieldType(s *rpc.Schema) string {
	if s == nil || s.Type == "" {
		return "any"
	}
	switch s.Type {
	case "string":
		if s.Format == "date-time" {
			return "time"
		}
		return "string"
	case "integer":
		switch {
		case s.Minimum != nil && *s.Minimum == math.MinInt64 && s.Maximum != nil && *s.Maximum == math.MaxInt64:
			return "int64"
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
	case "array":
		return fieldType(s.Items) + "[]"
	case "object":
		if extra, ok := s.AdditionalProperties.(*rpc.Schema); ok {
			return "map<" + fieldType(extra) + ">"
		}
		return "object"
	default:
		return s.Type
	}
}

func escapeTable(s string) string {
	return strings.ReplaceAll(s, "|", `\|`)
}
