package main

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

func TestSkillMachineSetup(t *testing.T) {
	home := skillHome(t)
	t.Setenv("PATH", t.TempDir())
	dirs := []string{".agents", ".claude", ".gemini/config"}
	for range 2 {
		results, err := installSkills(skillAgents, false)
		if err != nil || len(results) != len(dirs) {
			t.Fatalf("machine setup: %v, %v", results, err)
		}
		for _, dir := range dirs {
			path := filepath.Join(home, dir, "skills", "atelier", "SKILL.md")
			if got, err := os.ReadFile(path); err != nil || string(got) != skillFile {
				t.Fatalf("%s: %q, %v", path, got, err)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".codex")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unexpected Codex config directory: %v", err)
	}

	// Removing one agent's launcher must not remove the others or leave
	// something that the next server restart brings back.
	if _, stderr, code := cli(t, "", "skill", "remove", "--agent", "antigravity"); code != 0 {
		t.Fatal(stderr)
	}
	refreshInstalledSkills(slog.Default())
	states := skillStates(t)
	if states["antigravity"] != skillMissing || states["claude"] != skillInstalled || states["codex"] != skillInstalled {
		t.Fatalf("after removal: %v", states)
	}
}

func TestSkillLeavesDirectoryLinksAlone(t *testing.T) {
	for _, tc := range []struct{ agent, dir, target, content string }{
		{"claude", ".claude", "other", "user content"},
		{"codex", ".agents", ".codex/skills/atelier", skillMarker + "\nold"},
		{"antigravity", ".gemini/config", "dangling", ""},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			home := skillHome(t)
			dir := filepath.Join(home, tc.dir, "skills", "atelier")
			target := filepath.Join(home, tc.target)
			if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
				t.Fatal(err)
			}
			if tc.content != "" {
				if err := os.MkdirAll(target, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(target, "SKILL.md"), []byte(tc.content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(target, dir); err != nil {
				t.Fatal(err)
			}
			if got := skillStates(t)[tc.agent]; got != skillUnmanaged {
				t.Fatalf("state = %s, want unmanaged", got)
			}
			refreshInstalledSkills(slog.Default())
			if _, stderr, code := cli(t, "", "skill", "setup"); code != 5 {
				t.Fatalf("setup exit %d: %s", code, stderr)
			}
			if _, stderr, code := cli(t, "", "skill", "remove"); code != 0 {
				t.Fatal(stderr)
			}
			if dest, err := os.Readlink(dir); err != nil || dest != target {
				t.Fatalf("changed link: %q, %v", dest, err)
			}
			got, err := os.ReadFile(filepath.Join(target, "SKILL.md"))
			if string(got) != tc.content || (tc.content == "" && !errors.Is(err, fs.ErrNotExist)) {
				t.Fatalf("changed target: %q, %v", got, err)
			}
		})
	}
}
