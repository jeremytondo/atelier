// Package gh drives the GitHub CLI. Its login is the one setup makes, and the
// one the dotfiles and their history watcher use.
package gh

import (
	"context"
	"errors"
	"os/exec"
	"strings"

	"github.com/jeremytondo/atelier/internal/command"
)

// Host is the GitHub host setup logs in to.
const Host = "github.com"

// GH is one gh installation.
type GH struct {
	Path string
	Dir  string
}

// saved selects the machine's login, even when the calling shell has a
// different token or default host. Keep gh's diagnostics off user streams.
func (g GH) saved() command.Streams {
	return command.Streams{Dir: g.Dir, Env: []string{
		"GH_HOST=" + Host, "GH_TOKEN=", "GITHUB_TOKEN=",
		"GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "GH_DEBUG=", "GH_FORCE_TTY=", "NO_COLOR=1",
	}}
}

// LoggedIn reports whether gh has a working login to github.com.
func (g GH) LoggedIn(ctx context.Context) bool {
	err := g.saved().Run(ctx, g.Path, "auth", "status", "--hostname", Host, "--active")
	return err == nil
}

// LogIn stores a token as gh's login to github.com. The token goes through
// stdin, never an argument.
func (g GH) LogIn(ctx context.Context, token string) error {
	return g.saved().WithStdin(strings.NewReader(token+"\n")).Run(ctx, g.Path, "auth", "login", "--hostname", Host, "--with-token")
}

// Token returns the token of gh's login to github.com, wherever gh keeps it:
// in its hosts.yml, or in the system keyring, as on a Mac.
func (g GH) Token(ctx context.Context) (string, error) {
	return g.saved().Capture(ctx, g.Path, "auth", "token", "--hostname", Host)
}

// User returns the login gh is logged in as.
func (g GH) User(ctx context.Context) (string, error) {
	return g.saved().Capture(ctx, g.Path, "api", "user", "--jq", ".login")
}

// SSHKeys returns the public SSH keys on a GitHub account.
func (g GH) SSHKeys(ctx context.Context, login string) ([]string, error) {
	out, err := g.saved().Capture(ctx, g.Path, "api", "users/"+login+"/keys", "--jq", ".[].key")
	if err != nil || out == "" {
		return nil, err
	}
	return strings.Split(out, "\n"), nil
}

// ErrLogin means gh needs authentication or GitHub rejected the saved login.
var ErrLogin = errors.New("github.com login required")

// Scopes returns the OAuth scopes of gh's login to github.com, from the
// X-OAuth-Scopes header GitHub answers with. ok is false when there's no such
// header, as with a fine-grained token, whose permissions aren't scopes.
func (g GH) Scopes(ctx context.Context) (scopes []string, ok bool, err error) {
	// Keep the status line even when gh exits unsuccessfully. Only a 401 or
	// gh's authentication-required exit code establishes a login problem.
	var headers strings.Builder
	streams := g.saved()
	streams.Stdout = &headers
	err = streams.Run(ctx, g.Path, "api", "--hostname", Host, "--include", "--silent", "user")
	line, _, _ := strings.Cut(headers.String(), "\n")
	var status string
	if fields := strings.Fields(line); len(fields) >= 2 && strings.HasPrefix(fields[0], "HTTP/") {
		status = fields[1]
	}
	var exit *exec.ExitError
	if status == "401" || (errors.As(err, &exit) && exit.ExitCode() == 4) {
		return nil, false, ErrLogin
	}
	if err != nil {
		return nil, false, err
	}
	if status != "200" {
		return nil, false, errors.New("unexpected GitHub response")
	}
	scopes, ok = ParseScopes(headers.String())
	return scopes, ok, nil
}

// ParseScopes reads the X-OAuth-Scopes header from `gh api --include`'s
// output: a status line and headers, then a blank line and the body.
func ParseScopes(out string) (scopes []string, ok bool) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			break
		}
		name, value, found := strings.Cut(line, ":")
		if !found || !strings.EqualFold(strings.TrimSpace(name), "X-OAuth-Scopes") {
			continue
		}
		for _, scope := range strings.Split(value, ",") {
			if scope = strings.TrimSpace(scope); scope != "" {
				scopes = append(scopes, scope)
			}
		}
		return scopes, true
	}
	return nil, false
}
