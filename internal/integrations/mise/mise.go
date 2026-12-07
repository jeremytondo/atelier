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

// Mise is one mise installation. Streams.Dir is where it runs: mise reads
// the config files there, so setup runs it in the home directory, where no
// project's untrusted mise.toml can stop it.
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
	out, err := command.OutputIn(ctx, m.Dir, m.Path, "ls", "--installed", "--json", tool)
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
	path, err := command.OutputIn(ctx, m.Dir, m.Path, "exec", tool+"@"+version, "--", "sh", "-c", `command -v "$0"`, program)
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
// file, or it has no env list.
func Modules(home string) ([]string, error) {
	data, err := os.ReadFile(ModulesFile(home))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	env, err := findEnv(string(data))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", ModulesFile(home), err)
	}
	return env.modules, nil
}

// SetModules makes ModulesFile choose the given modules. It replaces only
// the file's top-level env list, keeping the rest, such as [settings], and
// refuses an env list it can't read, rather than lose what it says. A
// module the dotfiles don't define loads nothing.
func SetModules(home string, modules ...string) error {
	path := ModulesFile(home)
	quoted := make([]string, len(modules))
	for i, module := range modules {
		quoted[i] = strconv.Quote(module)
	}
	line := "env = [" + strings.Join(quoted, ", ") + "]\n"
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		content := "# The dotfiles' modules this machine loads, config.<name>.toml each.\n" +
			"# atelier setup writes the machine's role here.\n" + line
		return writeFile(path, content)
	case err != nil:
		return err
	}
	env, err := findEnv(string(data))
	if err != nil {
		return fmt.Errorf("%s: %w, so it's left as it is; write env = [%s] there yourself, then run setup again", path, err, strings.Join(quoted, ", "))
	}
	// A top-level key goes before any table, so a new one goes first.
	content := line + string(data)
	if env.found {
		content = string(data[:env.start]) + line + string(data[env.end:])
	}
	return writeFile(path, content)
}

// writeFile replaces path with content in one step, through a file beside
// it, so mise never reads half of it and a failed write leaves the old one.
func writeFile(path, content string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(content); err != nil {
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

// env is a miserc file's top-level env list: its modules, and the lines it
// spans, from start to end.
type env struct {
	modules    []string
	start, end int
	found      bool
}

// envKey is the env key, bare or quoted either way.
var envKey = regexp.MustCompile(`^[ \t]*(env|"env"|'env')[ \t]*=`)

// findEnv finds the top-level env list in a miserc file: an array of
// strings, quoted either way, on one line or several. An env that's
// anything else is an error.
func findEnv(data string) (env, error) {
	for offset := 0; offset < len(data); {
		end := strings.IndexByte(data[offset:], '\n')
		if end < 0 {
			end = len(data)
		} else {
			end += offset + 1
		}
		line := data[offset:end]
		if strings.HasPrefix(strings.TrimSpace(line), "[") {
			// A table: top-level keys come before any.
			return env{}, nil
		}
		if loc := envKey.FindStringIndex(line); loc != nil {
			modules, after, err := parseArray(data, offset+loc[1])
			if err != nil {
				return env{}, fmt.Errorf("can't read its env list: %w", err)
			}
			return env{modules: modules, start: offset, end: after, found: true}, nil
		}
		offset = end
	}
	return env{}, nil
}

// parseArray parses the TOML array of strings at data[i:], and the rest of
// its last line, which may only hold a comment. It returns the strings, and
// where the next line starts.
func parseArray(data string, i int) ([]string, int, error) {
	// skip passes spaces, and with lines set, newlines and comments too.
	skip := func(lines bool) {
		for i < len(data) {
			switch c := data[i]; {
			case c == ' ' || c == '\t' || c == '\r':
				i++
			case lines && c == '\n':
				i++
			case lines && c == '#':
				for i < len(data) && data[i] != '\n' {
					i++
				}
			default:
				return
			}
		}
	}
	skip(false)
	if i >= len(data) || data[i] != '[' {
		return nil, 0, errors.New("it isn't an array")
	}
	i++
	modules := []string{}
	for {
		skip(true)
		if i >= len(data) {
			return nil, 0, errors.New("the array doesn't end")
		}
		if data[i] == ']' {
			i++
			break
		}
		if strings.HasPrefix(data[i:], `"""`) || strings.HasPrefix(data[i:], `'''`) {
			return nil, 0, errors.New("it holds a multi-line string")
		}
		quote := data[i]
		if quote != '"' && quote != '\'' {
			return nil, 0, errors.New("it holds something other than strings")
		}
		j := i + 1
		for j < len(data) && data[j] != quote && data[j] != '\n' {
			if quote == '"' && data[j] == '\\' {
				j++
			}
			j++
		}
		if j >= len(data) || data[j] != quote {
			return nil, 0, errors.New("a string doesn't end")
		}
		module := data[i+1 : j]
		if quote == '"' {
			var err error
			if module, err = strconv.Unquote(data[i : j+1]); err != nil {
				return nil, 0, fmt.Errorf("can't read %s", data[i:j+1])
			}
		}
		modules = append(modules, module)
		i = j + 1
		skip(true)
		switch {
		case i < len(data) && data[i] == ',':
			i++
		case i >= len(data) || data[i] != ']':
			return nil, 0, errors.New("its strings aren't separated by commas")
		}
	}
	skip(false)
	if i < len(data) && data[i] == '#' {
		for i < len(data) && data[i] != '\n' {
			i++
		}
	}
	switch {
	case i == len(data):
		return modules, i, nil
	case data[i] == '\n':
		return modules, i + 1, nil
	}
	return nil, 0, errors.New("something follows the array on its line")
}

// Version returns mise's version, such as 2026.12.4.
func (m Mise) Version(ctx context.Context) (string, error) {
	out, err := command.OutputIn(ctx, m.Dir, m.Path, "version")
	if err != nil {
		return "", err
	}
	for _, field := range strings.Fields(out) {
		if field[0] >= '0' && field[0] <= '9' {
			return field, nil
		}
	}
	return "", fmt.Errorf("mise version printed no version: %q", out)
}

// SelfUpdate updates mise to its latest release.
func (m Mise) SelfUpdate(ctx context.Context) error {
	return m.Run(ctx, m.Path, "self-update", "--yes")
}

// Older reports whether mise version a is older than b, comparing their
// dot-separated numbers.
func Older(a, b string) bool {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := range max(len(as), len(bs)) {
		var x, y int
		if i < len(as) {
			x, _ = strconv.Atoi(as[i])
		}
		if i < len(bs) {
			y, _ = strconv.Atoi(bs[i])
		}
		if x != y {
			return x < y
		}
	}
	return false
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
