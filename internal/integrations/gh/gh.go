// Package gh drives the GitHub CLI. Its login is the one setup makes, and the
// one the dotfiles and their history watcher use.
package gh

import (
	"context"
	"strings"

	"github.com/jeremytondo/atelier/internal/command"
)

// Host is the GitHub host setup logs in to.
const Host = "github.com"

// GH is one gh installation.
type GH struct {
	Path string
	command.Streams
}

// LoggedIn reports whether gh has a working login to github.com.
func (g GH) LoggedIn(ctx context.Context) bool {
	_, err := command.Output(ctx, g.Path, "auth", "status", "--hostname", Host)
	return err == nil
}

// LogIn stores a token as gh's login to github.com. The token goes through
// stdin, never an argument.
func (g GH) LogIn(ctx context.Context, token string) error {
	return g.WithStdin(strings.NewReader(token+"\n")).Run(ctx, g.Path, "auth", "login", "--hostname", Host, "--with-token")
}

// Token returns the token of gh's login to github.com, wherever gh keeps it:
// in its hosts.yml, or in the system keyring, as on a Mac.
func (g GH) Token(ctx context.Context) (string, error) {
	return command.Output(ctx, g.Path, "auth", "token", "--hostname", Host)
}

// User returns the login gh is logged in as.
func (g GH) User(ctx context.Context) (string, error) {
	return command.Output(ctx, g.Path, "api", "user", "--jq", ".login")
}

// SSHKeys returns the public SSH keys on a GitHub account.
func (g GH) SSHKeys(ctx context.Context, login string) ([]string, error) {
	out, err := command.Output(ctx, g.Path, "api", "users/"+login+"/keys", "--jq", ".[].key")
	if err != nil || out == "" {
		return nil, err
	}
	return strings.Split(out, "\n"), nil
}

// Scopes returns the OAuth scopes of gh's login to github.com, from the
// X-OAuth-Scopes header GitHub answers with. ok is false when there's no such
// header, as with a fine-grained token, whose permissions aren't scopes.
func (g GH) Scopes(ctx context.Context) (scopes []string, ok bool, err error) {
	out, err := command.Output(ctx, g.Path, "api", "--hostname", Host, "--include", "user")
	if err != nil {
		return nil, false, err
	}
	scopes, ok = ParseScopes(out)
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
