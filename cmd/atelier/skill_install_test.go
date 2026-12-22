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
		t.Fatalf("unexpected legacy home: %v", err)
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

func TestSkillMigratesLegacyLinks(t *testing.T) {
	home := skillHome(t)
	src := filepath.Join(home, ".codex", "skills", "atelier")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	old := skillMarker + "\nprevious launcher"
	if err := os.WriteFile(filepath.Join(src, "SKILL.md"), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{".agents", ".claude", ".gemini/config"} {
		parent := filepath.Join(home, dir, "skills")
		if err := os.MkdirAll(parent, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(src, filepath.Join(parent, "atelier")); err != nil {
			t.Fatal(err)
		}
	}
	for _, a := range skillAgents {
		if state := skillStates(t)[a.id]; state != skillLinked {
			t.Fatalf("before migration: %s = %s", a.id, state)
		}
	}
	for range 2 {
		if _, stderr, code := cli(t, "", "skill", "setup"); code != 0 {
			t.Fatal(stderr)
		}
	}
	if got, err := os.ReadFile(filepath.Join(src, "SKILL.md")); err != nil || string(got) != old {
		t.Fatalf("migration wrote through the link: %q, %v", got, err)
	}
	for _, a := range skillAgents {
		in, err := inspectSkill(a)
		if err != nil || in.State != skillInstalled {
			t.Fatalf("%s: %v, %v", a.id, in, err)
		}
		if info, err := os.Lstat(filepath.Dir(in.Path)); err != nil || !info.IsDir() {
			t.Fatalf("expected real directory at %s: %v", in.Path, err)
		}
	}
	if _, stderr, code := cli(t, "", "skill", "remove"); code != 0 {
		t.Fatal(stderr)
	}
	if _, err := os.Stat(src); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("legacy launcher remains: %v", err)
	}
}

func TestSkillUnrelatedDirectoryLinks(t *testing.T) {
	home := skillHome(t)
	for _, tc := range []struct{ agent, target, content string }{
		{".claude", "other", skillMarker + "\nold"},
		{".agents", ".codex/skills/atelier", "user content"},
		{".gemini/config", "dangling", ""},
	} {
		dir := filepath.Join(home, tc.agent, "skills", "atelier")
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
	}
}

func TestSkillMigrationRestoresChangedDestination(t *testing.T) {
	home := skillHome(t)
	dir := filepath.Join(home, ".agents", "skills", "atelier")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "SKILL.md")
	if err := os.WriteFile(path, []byte("user replacement"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Simulate a replacement after setup recognized the original link.
	if err := migrateSkill(dir); err == nil {
		t.Fatal("accepted a changed destination")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "user replacement" {
		t.Fatalf("lost replacement: %q, %v", got, err)
	}
}

func TestSkillRemoveOneLegacyLink(t *testing.T) {
	home := skillHome(t)
	src := filepath.Join(home, ".codex", "skills", "atelier")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "SKILL.md"), []byte(skillFile), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{".agents", ".claude"} {
		parent := filepath.Join(home, dir, "skills")
		if err := os.MkdirAll(parent, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../../.codex/skills/atelier", filepath.Join(parent, "atelier")); err != nil {
			t.Fatal(err)
		}
	}
	if _, stderr, code := cli(t, "", "skill", "remove", "--agent", "claude"); code != 0 {
		t.Fatal(stderr)
	}
	states := skillStates(t)
	if states["claude"] != skillMissing || states["codex"] != skillLinked || states["codex-legacy"] != skillInstalled {
		t.Fatalf("unexpected states: %v", states)
	}
}
