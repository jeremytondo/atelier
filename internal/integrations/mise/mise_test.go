package mise

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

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
		"env = []\n":                        nil,
		"# a comment\nenv=['x']\n":          nil,
		"  env = [ \"desktop\" ] # mine\n":  {"desktop"},
		"[settings]\nexperimental = true\n": nil,
	} {
		if err := os.WriteFile(ModulesFile(home), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if modules, err := Modules(home); err != nil || !slices.Equal(modules, want) {
			t.Errorf("Modules() of %q = %q, %v, want %q", content, modules, err, want)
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
