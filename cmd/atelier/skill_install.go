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

func inspectSkill(a skillAgent) (skillInstall, error) {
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
	// The skill directory and the launcher must both be real entries.
	// A link to a managed launcher may belong to another installer.
	info, err := os.Lstat(dir)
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
