package mise

import (
	"os"
	"reflect"
	"slices"
	"testing"
)

// The fixtures are `mise outdated --json` and `mise outdated --json --bump`
// as mise 2026.11 prints them, with the home directory renamed.
func TestParseOutdated(t *testing.T) {
	const global = "/home/me/.config/mise/config.toml"
	for _, tt := range []struct {
		file  string
		names []string
		check Outdated
	}{
		{
			file:  "testdata/outdated.json",
			names: []string{"agy", "claude", "codex", "http:rex", "neovim", "node", "npm:skills"},
			check: Outdated{Name: "node", Requested: "lts", Current: "26.13.1", Latest: "26.14.0", Config: global},
		},
		{
			file:  "testdata/outdated-bump.json",
			names: []string{"agy", "claude", "codex", "go", "http:rex", "neovim", "node", "npm:skills"},
			check: Outdated{Name: "go", Requested: "1.26.7", Current: "1.26.7", Latest: "1.27.4", Bump: "1.27.4", Config: "/home/me/src/atelier/mise.toml"},
		},
	} {
		t.Run(tt.file, func(t *testing.T) {
			data, err := os.ReadFile(tt.file)
			if err != nil {
				t.Fatal(err)
			}
			tools, err := ParseOutdated(data)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, tool := range tools {
				names = append(names, tool.Name)
			}
			if !slices.Equal(names, tt.names) {
				t.Errorf("names = %q, want %q, sorted", names, tt.names)
			}
			i := slices.IndexFunc(tools, func(o Outdated) bool { return o.Name == tt.check.Name })
			if i < 0 || !reflect.DeepEqual(tools[i], tt.check) {
				t.Errorf("%s = %+v, want %+v", tt.check.Name, tools, tt.check)
			}
		})
	}
}

func TestParseOutdatedEdges(t *testing.T) {
	for _, empty := range []string{"", "{}", " \n"} {
		tools, err := ParseOutdated([]byte(empty))
		if err != nil || tools == nil || len(tools) != 0 {
			t.Errorf("ParseOutdated(%q) = %v, %v, want an empty list", empty, tools, err)
		}
	}
	// A tool the config requests but that isn't installed has no current.
	tools, err := ParseOutdated([]byte(`{"ripgrep":{"name":"ripgrep","requested":"latest","current":null,"bump":null,"latest":"15.1.0","source":{"type":"mise.toml","path":"/c.toml"},"new_field":1}}`))
	want := []Outdated{{Name: "ripgrep", Requested: "latest", Latest: "15.1.0", Config: "/c.toml"}}
	if err != nil || !reflect.DeepEqual(tools, want) {
		t.Errorf("not installed = %+v, %v, want %+v", tools, err, want)
	}
	if _, err := ParseOutdated([]byte(`[{"name":"node"}]`)); err == nil {
		t.Error("ParseOutdated(a list) succeeded, want an error")
	}
}

func TestValidTool(t *testing.T) {
	for _, tool := range []string{"node", "node@20", "node@lts", "npm:prettier", "aqua:cli/cli", "http:rex", "go:github.com/x/y@v1.2.3", "python@3.12.1", "ubi:owner/repo"} {
		if !ValidTool(tool) {
			t.Errorf("ValidTool(%q) = false", tool)
		}
	}
	for _, tool := range []string{"", "-y", "--bump", "--cd=/", "node bun", "node;rm", "$(x)", "node\n", "a`b`", "@20", string(make([]byte, 201))} {
		if ValidTool(tool) {
			t.Errorf("ValidTool(%q) = true", tool)
		}
	}
}

func TestArgs(t *testing.T) {
	for _, tt := range []struct {
		got, want []string
	}{
		{OutdatedArgs("/home/me", false, nil), []string{"--cd", "/home/me", "outdated", "--json"}},
		{OutdatedArgs("/home/me", true, []string{"node"}), []string{"--cd", "/home/me", "outdated", "--json", "--bump", "--", "node"}},
		{OutdatedArgs("", false, nil), []string{"outdated", "--json"}},
		{UpgradeArgs("/home/me", false, nil), []string{"--cd", "/home/me", "--yes", "upgrade", "--global"}},
		{UpgradeArgs("/home/me", true, []string{"node", "go@1.27"}), []string{"--cd", "/home/me", "--yes", "upgrade", "--global", "--bump", "--", "node", "go@1.27"}},
	} {
		if !slices.Equal(tt.got, tt.want) {
			t.Errorf("args = %q, want %q", tt.got, tt.want)
		}
	}
}
