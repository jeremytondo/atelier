package main

import (
	"context"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

// refusesJSON lists the leaf commands whose output is plain text, so they
// refuse --json with bad_request rather than print something else
// (TestPlainTextRefusesJSON). Every other leaf command names [--json] in its
// usage. Every command group, and atelier itself, refuses it too when run
// without a subcommand, since all it prints is its help.
var refusesJSON = []string{
	"setup", "server logs", "skill show",
	"help", "completion bash", "completion zsh", "completion fish", "completion powershell",
}

func TestSurfaceAccess(t *testing.T) {
	catalog := fullCatalog(t)
	methods := make(map[string]rpc.MethodDefinition, len(catalog.Methods))
	for _, m := range catalog.Methods {
		methods[m.Name] = m
	}
	for name, want := range map[string]struct {
		access     string
		transports []string
	}{
		"events.subscribe":            {access: "admitted", transports: []string{"websocket"}},
		"events.unsubscribe":          {access: "admitted", transports: []string{"websocket"}},
		"mac_test.preflight":          {access: "local_only", transports: []string{"post", "websocket"}},
		"mac_test.inventory":          {access: "admitted", transports: []string{"post", "websocket"}},
		"mac_test.console":            {access: "admitted", transports: []string{"post", "websocket"}},
		"mac_test.prepare":            {access: "admitted", transports: []string{"post", "websocket"}},
		"mac_test.cancel_preparation": {access: "admitted", transports: []string{"post", "websocket"}},
		"mac_test.attend":             {access: "local_only", transports: []string{"post", "websocket"}},
		"mac_test.remove_image":       {access: "local_only", transports: []string{"post", "websocket"}},
		"mac_test.status":             {access: "local_only", transports: []string{"post", "websocket"}},
		"mac_test.pull":               {access: "local_only", transports: []string{"post", "websocket"}},
		"mac_test.validate":           {access: "local_only", transports: []string{"post", "websocket"}},
		"transfer.start":              {access: "local_only", transports: []string{"post", "websocket"}},
		"host.call":                   {access: "local_only", transports: []string{"post", "websocket"}},
		"provider.register":           {access: "local_only", transports: []string{"websocket"}},
		"provider.unregister":         {access: "local_only", transports: []string{"websocket"}},
		"server.status":               {access: "admitted", transports: []string{"post", "websocket"}},
	} {
		m, ok := methods[name]
		if !ok {
			t.Errorf("missing method %s", name)
			continue
		}
		if m.Access != want.access || !slices.Equal(m.Transports, want.transports) {
			t.Errorf("%s access=%q transports=%v, want %q %v", name, m.Access, m.Transports, want.access, want.transports)
		}
	}

	// Internal RPC parameters like guard and follow must stay RPC-only and not
	// be exposed as CLI arguments.
	seenRPC := map[string]bool{}
	for _, m := range catalog.Methods {
		for _, param := range []string{"guard", "follow"} {
			if m.Params != nil && m.Params.Properties[param] != nil {
				seenRPC[param] = true
			}
		}
	}
	for _, param := range []string{"guard", "follow"} {
		if !seenRPC[param] {
			t.Errorf("%s missing from RPC parameter schemas", param)
		}
	}
	var checkArgs func(cmd *cobra.Command)
	checkArgs = func(cmd *cobra.Command) {
		for _, key := range strings.Fields(cmd.Annotations[rpcArguments]) {
			if key == "guard" || key == "follow" {
				t.Errorf("CLI command %q should not expose RPC-only parameter %q", cmd.CommandPath(), key)
			}
		}
		for _, sub := range cmd.Commands() {
			checkArgs(sub)
		}
	}
	checkArgs(newRootCmd(nil))
}

// Check relative links and heading anchors across the repo's Markdown files.
func TestSurfaceLinks(t *testing.T) {
	repo := os.DirFS("../..")
	pages := map[string]string{}
	// Limit discovery to documentation directories so local build products
	// and their dependencies never become test inputs.
	fence := regexp.MustCompile("(?ms)^ *```.*?^ *``` *$")
	for _, dir := range []string{".", "cmd/atelier/skill", "mac", "os"} {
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
	methods := make(map[string]rpc.MethodDefinition, len(catalog.Methods))
	needNoWait := map[string]bool{}
	for _, m := range catalog.Methods {
		methods[m.Name] = m
		if _, _, ok := strings.Cut(m.Name, "."); !ok {
			t.Errorf("method %q has no namespace prefix", m.Name)
		}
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
		if starts != job.StartsChange(m.Name) {
			t.Errorf("%s: job acceptance and registration disagree", m.Name)
		}
		// Interactive actions mutate an existing guest without starting a job.
		guestAction := (strings.HasPrefix(m.Name, "mac_test.") || strings.HasPrefix(m.Name, "vm.")) && m.Safety == rpc.Mutating && !starts
		if guestAction && !rpc.ChangesState(m.Name) {
			t.Errorf("%s: missing mutation checks", m.Name)
		}
		if (starts || guestAction || rpc.MinRevision(m.Name) > rpc.APIMinRevision) != slices.Contains(m.Notes, rpc.RevisionNote) {
			t.Errorf("%s: revision requirement disagrees with registration", m.Name)
		}
		if starts {
			for _, ex := range m.Examples {
				if !job.ValidAcceptance(ex.Result, m.Name, "") {
					t.Errorf("%s: invalid job acceptance example %s", m.Name, ex.Result)
				}
			}
			// RPC-only validation returns immediately through api call.
			if !strings.HasPrefix(m.Name, "vm.") && m.Name != "mac_test.validate" && m.Name != "mac_test.attend" && m.Name != "mac_test.pull" && m.Name != "mac_test.start" {
				needNoWait[m.Name] = true
			}
		}
		if len(m.Examples) == 0 {
			t.Errorf("method %s: must define at least one example", m.Name)
		}
	}

	// CLI tree invariants: every command is documented, leaf commands declare
	// Args, parent commands reject unknown subcommands, RPC annotations refer
	// to registered methods and params, and flags are kebab-case.
	flagNameRe := regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)
	var checkCmd func(cmd *cobra.Command, isRoot bool)
	checkCmd = func(cmd *cobra.Command, isRoot bool) {
		if cmd.Hidden {
			return
		}
		for i, name := range strings.Fields(cmd.Annotations[rpcMethod]) {
			m, ok := methods[name]
			if !ok {
				t.Errorf("%s refers to missing method %s", cmd.CommandPath(), name)
				continue
			}
			if i == 0 {
				for _, key := range strings.Fields(cmd.Annotations[rpcArguments]) {
					if m.Params.Properties[key] == nil {
						t.Errorf("%s argument %s is missing from %s", cmd.CommandPath(), key, name)
					}
				}
			}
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
