package mise

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jeremytondo/atelier/internal/testutil"
)

func TestGlobalEnv(t *testing.T) {
	home := testutil.SymlinkHome(t)
	physical, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"MISE_CONFIG_DIR=" + filepath.Join(physical, ".config", "mise")}
	for _, tc := range []struct {
		name, home, miseDir, xdg string
		want                     []string
	}{
		{"symlink", home, "", "", want},
		{"default XDG", home, "", filepath.Join(home, ".config"), want},
		{"physical", physical, "", "", nil},
		{"custom mise", home, "/other/mise", "", nil},
		{"custom XDG", home, "", "/other", nil},
		{"no home", "", "", "", nil},
		{"missing", filepath.Join(home, "missing"), "", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MISE_CONFIG_DIR", tc.miseDir)
			t.Setenv("XDG_CONFIG_HOME", tc.xdg)
			if got := GlobalEnv(tc.home); !slices.Equal(got, tc.want) {
				t.Fatalf("GlobalEnv(%q) = %q, want %q", tc.home, got, tc.want)
			}
		})
	}
}

func TestModules(t *testing.T) {
	home := t.TempDir()
	if modules, err := Modules(home); err != nil || modules != nil {
		t.Fatalf("Modules() with no file = %q, %v", modules, err)
	}
	if err := SetModules(home, "workstation", "work"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(ModulesFile(home))
	if err != nil {
		t.Fatal(err)
	}
	want := "# The dotfiles' modules this machine loads, config.<name>.toml each.\n" +
		"# atelier setup writes the machine's role here.\n" +
		"env = [\"workstation\", \"work\"]\n"
	if string(data) != want {
		t.Errorf("modules file = %q, want %q", data, want)
	}
	if modules, err := Modules(home); err != nil || !slices.Equal(modules, []string{"workstation", "work"}) {
		t.Errorf("Modules() = %q, %v", modules, err)
	}

	// A file written by hand, as mise's --save-env does.
	for content, want := range map[string][]string{
		"env = []\n":                                         {},
		"# a comment\nenv=['x']\n":                           {"x"},
		"  env = [ \"desktop\" ] # mine\n":                   {"desktop"},
		"[settings]\nexperimental = true\n":                  nil,
		"env = [\n  \"desktop\", # the role\n  'work',\n]\n": {"desktop", "work"},
		"[settings]\nenv = [\"not top-level\"]\n":            nil,
	} {
		if err := os.WriteFile(ModulesFile(home), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if modules, err := Modules(home); err != nil || !slices.Equal(modules, want) {
			t.Errorf("Modules() of %q = %q, %v, want %q", content, modules, err, want)
		}
	}
}

// TestSetModulesKeepsTheRest replaces only the top-level env list.
func TestSetModulesKeepsTheRest(t *testing.T) {
	for content, want := range map[string]string{
		"# mine\nenv = ['desktop', \"work\"] # roles\n\n[settings]\nexperimental = true\n": "# mine\nenv = [\"workstation\", \"work\"]\n\n[settings]\nexperimental = true\n",
		"env = [\n  \"desktop\",\n]\nexperimental = true\n":                                "env = [\"workstation\", \"work\"]\nexperimental = true\n",
		"[settings]\nexperimental = true\n":                                                "env = [\"workstation\", \"work\"]\n[settings]\nexperimental = true\n",
		"\"env\" = [\"desktop\"]\n":                                                        "env = [\"workstation\", \"work\"]\n",
		"'env' = [\"desktop\"]\n":                                                          "env = [\"workstation\", \"work\"]\n",
	} {
		home := t.TempDir()
		if err := os.MkdirAll(filepath.Dir(ModulesFile(home)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ModulesFile(home), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := SetModules(home, "workstation", "work"); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(ModulesFile(home)); string(got) != want {
			t.Errorf("SetModules() on %q = %q, want %q", content, got, want)
		}
		// Written through a file beside it, which is gone.
		if entries, _ := os.ReadDir(filepath.Dir(ModulesFile(home))); len(entries) != 1 {
			t.Errorf("SetModules() left %v", entries)
		}
	}
}

// TestSetModulesRefusesWhatItCantRead leaves an env it can't read alone.
func TestSetModulesRefusesWhatItCantRead(t *testing.T) {
	for _, content := range []string{
		"env = \"desktop\"\n",
		"env = [\"desktop\"\n",
		"env = [\"desktop\" \"work\"]\n",
		"env = ['''desktop''']\n",
		"env = [\"desktop\"] extra = 1\n",
	} {
		home := t.TempDir()
		if err := os.MkdirAll(filepath.Dir(ModulesFile(home)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ModulesFile(home), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Modules(home); err == nil {
			t.Errorf("Modules() read %q", content)
		}
		if err := SetModules(home, "workstation"); err == nil || !strings.Contains(err.Error(), `write env = ["workstation"] there yourself`) {
			t.Errorf("SetModules() on %q = %v", content, err)
		}
		if got, _ := os.ReadFile(ModulesFile(home)); string(got) != content {
			t.Errorf("SetModules() changed %q to %q", content, got)
		}
	}
}

func TestOlder(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		want bool
	}{
		{"2026.12.3", "2026.12.4", true},
		{"2026.9.10", "2026.12.4", true},
		{"2026.12.4", "2026.12.4", false},
		{"2027.1.0", "2026.12.4", false},
		{"2026.12", "2026.12.4", true},
	} {
		if got := Older(tt.a, tt.b); got != tt.want {
			t.Errorf("Older(%s, %s) = %v", tt.a, tt.b, got)
		}
	}
}

func TestAdopted(t *testing.T) {
	for name, tt := range map[string]struct {
		files map[string]string
		want  bool
	}{
		"fresh machine": {nil, false},
		"adopted": {map[string]string{
			"config.toml":       "",
			"config.local.toml": "[tools]\n\n[history.origin]\nurl = \"x\"\n",
		}, true},
		"paused before restoring the config": {map[string]string{
			"config.local.toml": "[history.origin]\n",
		}, false},
		"config without an origin": {map[string]string{
			"config.toml":       "",
			"config.local.toml": "[tools]\n",
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			dir := filepath.Join(home, ".config", "mise")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			for file, content := range tt.files {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if got := Adopted(home); got != tt.want {
				t.Errorf("Adopted() = %v, want %v", got, tt.want)
			}
		})
	}
}
