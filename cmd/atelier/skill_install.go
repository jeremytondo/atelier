package main

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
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
)

type skillInstall struct {
	Agent    string `json:"agent"`
	Name     string `json:"name"`
	Path     string `json:"path"`
	Detected bool   `json:"detected"`
	State    string `json:"state"`
}

func skillTarget(a skillAgent) (skillInstall, error) {
	home, err := a.home()
	if err != nil {
		return skillInstall{}, err
	}
	dir := filepath.Join(home, "skills", "atelier")
	in := skillInstall{Agent: a.id, Name: a.name, Path: filepath.Join(dir, "SKILL.md")}
	in.Detected = isAgentDir(home)
	if a.id == "codex" && os.Getenv(a.env) == "" {
		// Codex may already be configured before its shared skill directory exists.
		in.Detected = in.Detected || isAgentDir(filepath.Join(filepath.Dir(home), ".codex"))
	}
	return in, nil
}

func inspectSkill(a skillAgent) (skillInstall, error) {
	in, err := skillTarget(a)
	if err != nil {
		return in, err
	}
	// The skill directory and the launcher must both be real entries.
	// A link to a managed launcher may belong to another installer.
	info, err := os.Lstat(filepath.Dir(in.Path))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		in.State = skillMissing
		return in, nil
	case err != nil:
		return in, err
	case info.IsDir():
		in.State, err = launcherState(in.Path)
	default:
		in.State = skillUnmanaged
	}
	return in, err
}

func isAgentDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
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

func refreshInstalledSkills(logger *slog.Logger) {
	for _, agent := range skillAgents {
		in, err := inspectSkill(agent)
		if err == nil && in.State == skillOutdated {
			err = writeSkill(in.Path)
		}
		if err != nil {
			logger.Warn("could not refresh Atelier skill", "agent", agent.id, "err", err)
		}
	}
}

// An error in one agent home must not block the others or machine setup.
func installSkills(agents []skillAgent, detectedOnly bool) ([]skillInstall, error) {
	var results []skillInstall
	var failures []error
	for _, a := range agents {
		in, err := skillTarget(a)
		if err == nil {
			if detectedOnly && !in.Detected {
				continue
			}
			err = installSkill(in.Path)
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", a.name, err))
			continue
		}
		in.State = skillInstalled
		results = append(results, in)
	}
	return results, errors.Join(failures...)
}

func installSkill(path string) error {
	// Replace a link at skills/atelier before creating anything inside it.
	dir := filepath.Dir(path)
	info, err := os.Lstat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	case err != nil:
		return err
	case !info.IsDir():
		if err := os.Remove(dir); err != nil {
			return err
		}
		if err := os.Mkdir(dir, 0o755); err != nil {
			return err
		}
	default:
		// Rename replaces a file or symlink directly. Preserve a directory
		// occupying the filename without recursively deleting its contents.
		if entry, err := os.Lstat(path); err == nil && entry.IsDir() {
			backup, err := os.MkdirTemp(dir, ".previous-*")
			if err != nil {
				return err
			}
			if err := os.Rename(path, filepath.Join(backup, "SKILL.md")); err != nil {
				os.Remove(backup)
				return err
			}
		} else if err == nil && entry.Mode().IsRegular() && entry.Size() == int64(len(skillFile)) {
			if data, err := os.ReadFile(path); err == nil && string(data) == skillFile {
				return nil
			}
		}
	}
	return writeSkill(path)
}

func writeSkill(path string) error {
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
	return os.Rename(tmp.Name(), path)
}
