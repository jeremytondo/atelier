package main

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/jeremytondo/atelier/internal/rpc"
)

type skillAgent struct {
	id, name string
	env, dir string
}

var skillAgents = []skillAgent{
	{id: "claude", name: "Claude Code", env: "CLAUDE_CONFIG_DIR", dir: ".claude"},
	{id: "codex", name: "Codex", env: "CODEX_HOME", dir: ".agents"},
	{id: "antigravity", name: "Antigravity", dir: ".gemini/config"},
}

// Leave the original source in place during migration. Older installations
// can still require it, even after all three links have been replaced.
var legacyCodex = skillAgent{id: "codex-legacy", name: "Legacy Codex", dir: ".codex"}

func (a skillAgent) home() (string, error) {
	if a.env != "" {
		if dir := os.Getenv(a.env); dir != "" {
			return dir, nil
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, a.dir), nil
}

const (
	skillMissing   = "missing"
	skillInstalled = "installed"
	skillOutdated  = "outdated"
	skillUnmanaged = "unmanaged"
	skillLinked    = "linked"
)

type skillInstall struct {
	Agent    string `json:"agent"`
	Name     string `json:"name"`
	Path     string `json:"path"`
	Detected bool   `json:"detected"`
	State    string `json:"state"`
}

func inspectSkill(a skillAgent) (skillInstall, error) {
	home, err := a.home()
	if err != nil {
		return skillInstall{}, err
	}
	dir := filepath.Join(home, "skills", "atelier")
	in := skillInstall{Agent: a.id, Name: a.name, Path: filepath.Join(dir, "SKILL.md")}
	in.Detected = isAgentDir(home)
	if a.id == "codex" && os.Getenv(a.env) == "" {
		old, err := legacyCodex.home()
		if err != nil {
			return in, err
		}
		in.Detected = in.Detected || isAgentDir(old)
	}
	info, err := os.Lstat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		in.State = skillMissing
		return in, nil
	case err != nil:
		return in, err
	case info.IsDir():
		in.State, err = launcherState(in.Path)
	case info.Mode()&os.ModeSymlink != 0 && a != legacyCodex:
		in.State, err = linkedSkillState(dir)
	default:
		in.State = skillUnmanaged
	}
	return in, err
}

func isAgentDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// Only recognize the old layout: a direct link to this user's real
// .codex/skills/atelier directory containing an Atelier-owned launcher.
// HOME can have two spellings, e.g. /home and /var/home.
func linkedSkillState(dir string) (string, error) {
	old, err := legacyCodex.home()
	if err != nil {
		return "", err
	}
	source := filepath.Join(old, "skills", "atelier")
	target, err := os.Readlink(dir)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(target) {
		// Preserve the kernel's interpretation of ".." after symlinks.
		target = filepath.Dir(dir) + "/" + target
	}
	src, err := os.Lstat(source)
	if err != nil || !src.IsDir() {
		return skillUnmanaged, nil
	}
	dst, err := os.Lstat(target)
	if err != nil || !os.SameFile(src, dst) {
		return skillUnmanaged, nil
	}
	state, err := launcherState(filepath.Join(source, "SKILL.md"))
	if state == skillInstalled || state == skillOutdated {
		return skillLinked, nil
	}
	return skillUnmanaged, err
}

func launcherState(path string) (string, error) {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return skillMissing, nil
	case err != nil:
		return "", err
	case !info.Mode().IsRegular():
		return skillUnmanaged, nil
	}
	data, err := os.ReadFile(path)
	switch {
	case err != nil:
		return "", err
	case string(data) == skillFile:
		return skillInstalled, nil
	case strings.Contains(string(data), skillMarker):
		return skillOutdated, nil
	default:
		return skillUnmanaged, nil
	}
}

// Status, refresh and untargeted removal also cover pre-migration installs.
// Never create the legacy source, or cross into it from a custom CODEX_HOME.
func installedSkillTargets() []skillAgent {
	if os.Getenv("CODEX_HOME") == "" {
		if in, err := inspectSkill(legacyCodex); err == nil && (in.State == skillInstalled || in.State == skillOutdated) {
			return append(skillAgents, legacyCodex)
		}
	}
	return skillAgents
}

func refreshInstalledSkills(logger *slog.Logger) {
	for _, agent := range installedSkillTargets() {
		in, err := inspectSkill(agent)
		if err == nil && in.State == skillOutdated {
			err = writeSkill(in.Path, true)
		}
		if err != nil {
			logger.Warn("could not refresh Atelier skill", "agent", agent.id, "err", err)
		}
	}
}

// Install every requested target independently. An unmanaged skill in
// one agent must not block the others or machine setup.
func installSkills(agents []skillAgent, detectedOnly bool) ([]skillInstall, error) {
	var results []skillInstall
	var failures []error
	var refused []string
	for _, a := range agents {
		in, err := inspectSkill(a)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", a.name, err))
			continue
		}
		if detectedOnly && !in.Detected {
			continue
		}
		switch in.State {
		case skillUnmanaged:
			refused = append(refused, in.Path)
		case skillMissing:
			if err = os.MkdirAll(filepath.Dir(in.Path), 0o755); err == nil {
				err = writeSkill(in.Path, false)
			}
		case skillOutdated:
			err = writeSkill(in.Path, true)
		case skillLinked:
			err = migrateSkill(filepath.Dir(in.Path))
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", a.name, err))
			continue
		}
		if in.State != skillUnmanaged {
			in.State = skillInstalled
		}
		results = append(results, in)
	}
	if len(refused) > 0 {
		failures = append(failures, rpc.Errorf(rpc.CodeRefused, "left %s alone: atelier didn't install it", strings.Join(refused, " and ")))
	}
	return results, errors.Join(failures...)
}

// Stage a complete directory and atomically exchange it with the old link.
// Never write through a link or recursively delete anything we displaced.
func migrateSkill(dir string) error {
	stage, err := os.MkdirTemp(filepath.Dir(dir), ".atelier-*")
	if err != nil {
		return err
	}
	path := filepath.Join(stage, "SKILL.md")
	if err := os.WriteFile(path, []byte(skillFile), 0o644); err != nil {
		os.Remove(path)
		os.Remove(stage)
		return err
	}
	if err := swapSkillPaths(stage, dir); err != nil {
		os.Remove(path)
		os.Remove(stage)
		return err
	}
	// A second setup or a user edit may have replaced the link since
	// inspection. Restore anything we didn't intend to displace.
	if state, err := linkedSkillState(stage); err != nil || state != skillLinked {
		if err := swapSkillPaths(stage, dir); err != nil {
			return fmt.Errorf("restore %s from %s: %w", dir, stage, err)
		}
		os.Remove(path)
		os.Remove(stage)
		return fmt.Errorf("%s changed during migration; run skill setup again", dir)
	}
	return os.Remove(stage)
}

// Publish a complete launcher even when several agents share its directory.
func writeSkill(path string, replace bool) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".SKILL.md.*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(skillFile); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if !replace {
		return os.Link(tmp.Name(), path)
	}
	return os.Rename(tmp.Name(), path)
}
