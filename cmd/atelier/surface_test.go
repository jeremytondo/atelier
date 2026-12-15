package main

import (
	"context"
	"flag"
	"fmt"
	"maps"
	"math"
	"os"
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
)

var updateSurface = flag.Bool("update", false, "rewrite the generated CLI and API reference")

// namespaceCLI maps every registered RPC namespace to how it is reached from
// the CLI. TestSurfaceInvariants requires this table to stay in lockstep with
// the registered server namespaces plus the Mac provider.
var namespaceCLI = map[string]string{
	"events":   commandLink("atelier events") + " over `/ws`",
	"fleet":    commandLink("atelier fleet") + " or " + commandLink("atelier api call") + " for the local relay `fleet.call`",
	"help":     commandLink("atelier api list") + " and " + commandLink("atelier api describe"),
	"host":     commandLink("atelier version") + " and " + commandLink("atelier api call"),
	"mac":      commandLink("atelier mac") + " with Atelier.app connected",
	"mise":     commandLink("atelier tools"),
	"job":      commandLink("atelier job"),
	"os":       commandLink("atelier os") + " or `--direct` for local bootc recovery",
	"provider": "Local `/ws` only, for providers such as Atelier.app",
	"rex":      commandLink("atelier api call"),
	"server":   commandLink("atelier status") + " and " + commandLink("atelier whoami"),
	"service":  commandLink("atelier service") + " and " + commandLink("atelier update"),
	"t3":       commandLink("atelier api call"),
}

// refusesJSON lists the leaf commands whose output is plain text, so they
// refuse --json with bad_request rather than print something else
// (TestPlainTextRefusesJSON). Every other leaf command names [--json] in its
// usage. Every command group, and atelier itself, refuses it too when run
// without a subcommand, since all it prints is its help. Rendered into
// docs/cli.md.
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

func TestSurfaceLinks(t *testing.T) {
	pages := renderSurface(t)
	anchors := map[string]bool{}
	// The generated headings use ASCII words, spaces and code spans.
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
	link := regexp.MustCompile(`\]\(([^)#]*)(#[^)]+)\)`)
	for page, text := range pages {
		for _, match := range link.FindAllStringSubmatch(text, -1) {
			file := match[1]
			if file == "" {
				file = page
			}
			if _, generated := pages[file]; generated && !anchors[file+match[2]] {
				t.Errorf("%s links to missing %s%s", page, file, match[2])
			}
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
			cliName := strings.Replace(m.Name, "mise.", "tools.", 1)
			if m.Name == "service.update" {
				cliName = "update"
			}
			path := strings.Split(cliName, ".")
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
	commands   map[string][]string
}

func renderSurface(t *testing.T) map[string]string {
	t.Helper()
	catalog := fullCatalog(t)
	ref := surface{
		byNS:     make(map[string][]rpc.MethodDefinition),
		methods:  make(map[string]rpc.MethodDefinition),
		commands: make(map[string][]string),
	}
	for _, m := range catalog.Methods {
		ns, _, _ := strings.Cut(m.Name, ".")
		ref.byNS[ns] = append(ref.byNS[ns], m)
		ref.methods[m.Name] = m
	}
	ref.namespaces = slices.Sorted(maps.Keys(ref.byNS))
	cli := ref.renderCLI(t, newRootCmd(nil))
	return map[string]string{
		"reference.md": ref.renderIndex(),
		"cli.md":       cli,
		"api.md":       ref.renderAPI(catalog.ErrorCodes),
	}
}

func (ref surface) renderIndex() string {
	var b strings.Builder
	b.WriteString(generated + "# Atelier reference\n\n")
	b.WriteString("**[CLI commands](cli.md)** · Find a command, check its flags or copy an example. See [global flags](cli.md#global-flags) and [exit codes](cli.md#exit-codes).\n\n")
	b.WriteString("**[RPC methods](api.md)** · Build a client, check [access and transport](api.md#access-and-transport) or look up an [error code](api.md#error-codes).\n\n")
	b.WriteString("## Inspect a machine\n\n")
	b.WriteString("These commands check the local server, list its jobs and show the schema and examples for one method. Replace `local` with a peer name to inspect that server.\n\n")
	b.WriteString("```sh\natelier -S local status\natelier -S local job list\natelier -S local api describe job.get\n```\n\n")
	b.WriteString("For walkthroughs, see [machine setup](setup.md) and [job recovery](jobs.md). See [architecture and trust](architecture.md) for how machines connect.\n\n")
	b.WriteString("## Find a command or method\n\n")
	fmt.Fprintf(&b, "This checkout defines %d methods across %d namespaces. Run `atelier api list` to see what the selected server offers.\n\n", len(ref.methods), len(ref.namespaces))
	b.WriteString("| RPC namespace | Methods | CLI entry point |\n| --- | ---: | --- |\n")
	for _, ns := range ref.namespaces {
		fmt.Fprintf(&b, "| [`%s.*`](api.md#%s) | %d | %s |\n", ns, ns, len(ref.byNS[ns]), namespaceCLI[ns])
	}
	b.WriteString("\nGenerated from the CLI, the server registry and the Mac provider registration. Run `mise run core:surface` to refresh all three pages.\n")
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
	b.WriteString("Run `atelier --help` for all commands or add `--help` to any command, such as `atelier job get --help`.\n\n")
	b.WriteString("| Command | Description |\n| --- | --- |\n")
	for _, sub := range root.Commands() {
		if !sub.Hidden {
			fmt.Fprintf(&b, "| %s | %s |\n", commandLink(sub.CommandPath()), escapeTable(sub.Short))
		}
	}
	b.WriteString("\n## Global flags\n\nPlace these before or after the command.\n")
	writeFlags(&b, root.PersistentFlags())
	b.WriteString("\nUse `-S local` to override a configured peer. A blank server name is invalid. A failed connection never falls back to local.\n")
	fmt.Fprintf(&b, "\n- **Local only** · %s reject remote targets with `bad_request`.\n", formatCodeList(localOnly))
	fmt.Fprintf(&b, "- **Plain text** · %s reject `--json` with `bad_request`. So do `atelier` and command groups run without a subcommand. Explicit `--help` still works with `--json`.\n", formatCodeList(refusesJSON))
	b.WriteString("\n## Reading the examples\n\n")
	b.WriteString("Brackets mark optional arguments. A vertical bar (`|`) separates alternatives. Repeat a key marked `...` for multiple values, as in `hosts=mini hosts=ws1`. Quote values containing spaces. Replace sample machine names and IDs with your own.\n")
	b.WriteString("\nChanges that accept `--no-wait` normally wait for completion. Use the flag to get the job ID immediately. If the first reply is lost, check [job recovery](jobs.md) before attempting another change.\n")
	for _, sub := range root.Commands() {
		ref.writeCommand(t, &b, sub, "##")
	}
	b.WriteString("\n## Exit codes\n\nSuccessful commands exit with `0`. For errors, see the [RPC error and CLI exit code table](api.md#error-codes).\n\n")
	b.WriteString("`atelier job wait` and `atelier job logs -f` report the job outcome with these codes.\n\n")
	b.WriteString("| Job state | Exit | Meaning |\n| --- | --- | --- |\n")
	for _, e := range jobExits {
		fmt.Fprintf(&b, "| `%s` | `%d` | %s |\n", e.state, e.exit, escapeTable(e.advice))
	}
	return b.String()
}

// These commands have custom CLI behavior outside methodCommand.
var relatedMethods = map[string][]string{
	"atelier fleet update": {"service.update"},
	"atelier status":       {"server.status"},
	"atelier whoami":       {"server.whoami"},
	"atelier version":      {"server.status", "host.status", "host.mac_version"},
	"atelier api list":     {"help.all"},
	"atelier api describe": {"help.method"},
	"atelier events":       {"events.subscribe", "events.unsubscribe"},
	"atelier job logs":     {"job.get"},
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
	switch path {
	case "atelier os":
		b.WriteString("\nUse `--direct` for local bootc recovery without the server. It cannot be combined with `--no-wait`.\n")
	case "atelier job":
		b.WriteString("\nUse the same server and job ID throughout. The CLI retries job reads for up to 2m per outage, or 15m for OS commands requesting a reboot, within the original wait. Log followers allow 2m per outage.\n")
	case "atelier fleet update":
		b.WriteString("\nRun on the local coordinator. Omitting hosts includes all members. See [Update Atelier](setup.md#update-atelier) for activation and recovery.\n")
	case "atelier job wait":
		b.WriteString("\nThe default wait is 30s. Text includes the job and host IDs. With `--json` the RPC result includes `done=false` on expiry ([exit 10](#exit-codes)).\n")
	case "atelier service logs":
		b.WriteString("\nUse `-f` to follow new lines for up to an hour. Interrupting the stream asks the server to stop the log job.\n")
	}
	if example := cmd.Example; example != "" {
		fmt.Fprintf(b, "\n```sh\n%s\n```\n", strings.ReplaceAll(strings.TrimSpace(example), "\n  ", "\n"))
	}
	related := relatedMethods[path]
	if name := cmd.Annotations[rpcMethod]; name != "" {
		m, ok := ref.methods[name]
		if !ok {
			t.Fatalf("%s refers to missing method %s", path, name)
		}
		keys := strings.Fields(cmd.Annotations[rpcArguments])
		for _, key := range keys {
			if m.Params.Properties[key] == nil {
				t.Fatalf("%s argument %s is missing from %s", path, key, name)
			}
		}
		if m.Access == "local_only" {
			b.WriteString("\nLocal only. Run with `-S local` on that machine.\n")
		}
		writeParams(b, m.Params, keys, "Argument")
		related = append([]string{name}, related...)
	}
	writeFlags(b, cmd.LocalFlags())
	if len(related) > 0 {
		var links []string
		for _, name := range related {
			if _, ok := ref.methods[name]; !ok {
				t.Fatalf("%s refers to missing method %s", path, name)
			}
			links = append(links, methodLink(name))
			ref.commands[name] = append(ref.commands[name], commandLink(path))
		}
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
	b.WriteString(generated + "# Atelier RPC API\n\n[Reference](reference.md) · [CLI commands](cli.md) · [Protocol](#protocol) · [Error codes](#error-codes)\n\n")
	var links []string
	for _, ns := range ref.namespaces {
		links = append(links, fmt.Sprintf("[`%s`](#%s)", ns, ns))
	}
	fmt.Fprintf(&b, "**Namespaces** %s\n", strings.Join(links, " · "))
	b.WriteString("\n## Protocol\n\n")
	fmt.Fprintf(&b, "This checkout supports API revision `%d` (minimum `%d`). Check `server.status` on the target before making changes.\n\n", server.APIRevision, server.APIMinRevision)
	b.WriteString("Send JSON-RPC 2.0 requests with `snake_case` fields and an object for `params`. Unknown parameters return `bad_request`.\n\n")
	b.WriteString("```json\n{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"job.list\",\"params\":{\"state\":\"running\"}}\n```\n\n")
	b.WriteString("For full JSON Schemas and examples, run `atelier api describe job.list` with the method you need, or fetch `GET /llms.txt`.\n")
	b.WriteString("\n### Access and transport\n\n")
	b.WriteString("Connect through `server.sock` locally or `http://<host>.<tailnet>.ts.net:8443` over WireGuard (`-S <host>` in the CLI). See [transport and trust](architecture.md#transport--trust).\n\n")
	b.WriteString("- **Transport** · `post` uses `POST /rpc`. `websocket` uses `GET /ws`.\n")
	b.WriteString("- **Access** · `admitted` includes local callers and admitted peers. `local_only` requires `server.sock`.\n")
	b.WriteString("- **Safety** · `read_only` and `mutating` describe effects. Neither grants access.\n")
	b.WriteString("- **Capability** · The selected server must provide the listed capability. Runtime checks such as Mac Accessibility permission can still fail.\n\n")
	b.WriteString("Check live availability with `atelier api list` or `GET /api/help` for POST, or call `help.all` on a WebSocket for that session. `atelier api list --json` returns the full `help.all` object with `methods[]` and `error_codes[]`. Dispatch rechecks access, transport and capability.\n")
	b.WriteString("\n### Revision header\n\n")
	fmt.Fprintf(&b, "For methods marked **Revision required**, send `%s: %d` on each `POST /rpc` or on the `GET /ws` handshake, including changes through `fleet.call`. The CLI supplies it automatically.\n\n", rpc.RevisionHeader, rpc.APIRevision)
	b.WriteString("Missing or incompatible declarations return `not_supported` before dispatch. Reads and discovery remain available. Discovery marks affected methods with `unavailable_reason=incompatible_revision`. See [revision 7 migration](setup.md#upgrade-a-revision-7-server).\n\n")
	b.WriteString("A notification-only VM sees only the revision range, help and a connected, admitted `mac.notify`. That grant also requires the header to send a notification.\n")
	b.WriteString("\n### Job results\n\n")
	b.WriteString("A job snapshot includes the `job_id`, `host_id`, kind and state. Use [`job.wait`](#jobwait) or [`atelier job wait`](cli.md#atelier-job-wait) on the same host. Both default to 30s. Pass `timeout=0s` to check once.\n\n")
	b.WriteString("If a change reply is lost, acceptance may be unknown even through `fleet.call`. Check the destination’s history and current state before another change. See [job recovery](jobs.md).\n")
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
			if job.StartsChange(m.Name) {
				b.WriteString(" · [**Revision required**](#revision-header)")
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
			fmt.Fprintf(&b, "\n**Result** %s\n", resultFields(m.Result))
			if cmds := ref.commands[m.Name]; len(cmds) > 0 {
				fmt.Fprintf(&b, "\n**CLI** %s\n", strings.Join(cmds, ", "))
			}
		}
	}
	b.WriteString("\n## Error codes\n\nErrors include a string code in `error.data.code` and the offending field in `error.data.field` when applicable. See also [job exit codes](cli.md#exit-codes).\n\n")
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
		if desc == "" {
			switch key {
			case "job_id":
				desc = "ID of the job on the selected server."
			case "body":
				desc = "Notification text."
			case "subtitle":
				desc = "Subtitle below the notification title."
			}
		}
		if len(p.Enum) > maxInlineChoices {
			desc = strings.TrimSpace(desc + " See allowed values below.")
		} else if len(p.Enum) > 0 {
			desc = strings.TrimSpace(desc + " " + formatCodeList(p.Enum))
		}
		fmt.Fprintf(b, "| `%s` | %s | `%s` | %s |\n", key, need, fieldType(p), escapeTable(strings.ReplaceAll(desc, "<", "&lt;")))
	}
	for _, key := range keys {
		if values := s.Properties[key].Enum; len(values) > maxInlineChoices {
			fmt.Fprintf(b, "\n**Allowed values for `%s`** %s\n", key, formatCodeList(values))
		}
	}
}

func resultFields(s *rpc.Schema) string {
	if isJobSnapshot(s) {
		result := "[Job snapshot](#job-results)"
		if s.Properties["done"] != nil {
			result += " with `done` indicating whether the job has ended."
		}
		return result
	}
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
