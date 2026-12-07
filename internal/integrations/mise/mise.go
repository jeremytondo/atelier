// Package mise drives mise, which installs Atelier's tools, gh and the core
// among them, and adopts the owner's dotfiles.
package mise

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jeremytondo/atelier/internal/command"
)

// Mise is one mise installation.
type Mise struct {
	Path string
	command.Streams
}

// Find returns mise in ~/.local/bin, where its installer puts it, or else on
// PATH.
func Find(home string) (string, error) {
	path := filepath.Join(home, ".local", "bin", "mise")
	if info, err := os.Stat(path); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
		return path, nil
	}
	return exec.LookPath("mise")
}

// Installed returns the newest installed version of a tool, or "" when none
// is installed.
func (m Mise) Installed(ctx context.Context, tool string) (string, error) {
	out, err := command.Output(ctx, m.Path, "ls", "--installed", "--json", tool)
	if err != nil {
		return "", err
	}
	var versions []struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal([]byte(out), &versions); err != nil {
		return "", fmt.Errorf("reading mise ls: %w", err)
	}
	if len(versions) == 0 {
		return "", nil
	}
	return versions[len(versions)-1].Version, nil
}

// Install installs a tool, such as gh@latest, without adding it to any
// config.
func (m Mise) Install(ctx context.Context, spec string) error {
	return m.Run(ctx, m.Path, "install", spec)
}

// Which returns the path of a program from an installed version of a tool,
// which needn't be in any config.
func (m Mise) Which(ctx context.Context, tool, version, program string) (string, error) {
	path, err := command.Output(ctx, m.Path, "exec", tool+"@"+version, "--", "sh", "-c", `command -v "$0"`, program)
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", fmt.Errorf("%s@%s has no %s", tool, version, program)
	}
	return path, nil
}

// Adopt adopts the dotfiles from a GitHub repository, then installs the tools
// they list. A fresh machine's starter files, such as ~/.zshrc and gh's
// config.yml, differ from the dotfiles, so the dotfiles' versions replace
// them, and mise saves each one first. mise's git commands authenticate with
// mise's own GitHub token; see WithGitHubToken.
func (m Mise) Adopt(ctx context.Context, repo string) error {
	return m.Run(ctx, m.Path, "bootstrap", "--adopt", repo, "--take-remote-all", "--yes")
}

// WithGitHubToken returns mise with a GitHub token in its environment, unless
// the environment already has one. mise's own git commands, which download
// and sync the dotfiles, find a token only in the environment, mise's own
// GitHub login, its github_tokens.toml, or gh's hosts.yml. gh keeps its login
// in hosts.yml on Linux, but in the Keychain on a Mac, where git would ask for
// a password instead.
func (m Mise) WithGitHubToken(token string) Mise {
	for _, name := range []string{"MISE_GITHUB_TOKEN", "GITHUB_API_TOKEN", "GITHUB_TOKEN"} {
		if os.Getenv(name) != "" {
			return m
		}
	}
	m.Env = append(slices.Clip(m.Env), "MISE_GITHUB_TOKEN="+token)
	return m
}

// Bootstrap brings adopted dotfiles up to date and installs their tools.
func (m Mise) Bootstrap(ctx context.Context) error {
	return m.Run(ctx, m.Path, "bootstrap", "--yes")
}

// ModulesFile is where a machine chooses which of the dotfiles' optional
// modules it loads, as mise's env list. Each module is a config.<name>.toml
// beside the global config. The file is the machine's own: the dotfiles never
// track it.
func ModulesFile(home string) string {
	return filepath.Join(home, ".config", "mise", "miserc.local.toml")
}

// Modules returns the modules ModulesFile chooses, or none when there's no
// file. It reads only the env list, on one line, which is how SetModules
// writes it.
func Modules(home string) ([]string, error) {
	data, err := os.ReadFile(ModulesFile(home))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		m := envLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		var modules []string
		for _, quoted := range quotedString.FindAllString(m[1], -1) {
			if module, err := strconv.Unquote(quoted); err == nil {
				modules = append(modules, module)
			}
		}
		return modules, nil
	}
	return nil, nil
}

var (
	envLine      = regexp.MustCompile(`^\s*env\s*=\s*\[(.*)\]`)
	quotedString = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
)

// SetModules writes ModulesFile with the given modules. A module the
// dotfiles don't define loads nothing.
func SetModules(home string, modules ...string) error {
	path := ModulesFile(home)
	quoted := make([]string, len(modules))
	for i, module := range modules {
		quoted[i] = strconv.Quote(module)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	content := "# The dotfiles' modules this machine loads, config.<name>.toml each.\n" +
		"# atelier setup writes the machine's role here.\n" +
		"env = [" + strings.Join(quoted, ", ") + "]\n"
	return os.WriteFile(path, []byte(content), 0o644)
}

// Uninstall removes every installed version of a tool.
func (m Mise) Uninstall(ctx context.Context, tool string) error {
	return m.Run(ctx, m.Path, "uninstall", "--all", tool)
}

// Adopted reports whether the dotfiles are adopted. Adoption records the
// origin in the machine-local config, then restores the files. An adoption
// that paused has the origin but no restored config, and adopting again
// completes it.
func Adopted(home string) bool {
	dir := filepath.Join(home, ".config", "mise")
	if _, err := os.Stat(filepath.Join(dir, "config.toml")); err != nil {
		return false
	}
	local, err := os.Open(filepath.Join(dir, "config.local.toml"))
	if err != nil {
		return false
	}
	defer local.Close()
	lines := bufio.NewScanner(local)
	for lines.Scan() {
		if strings.HasPrefix(lines.Text(), "[history.origin]") {
			return true
		}
	}
	return false
}
