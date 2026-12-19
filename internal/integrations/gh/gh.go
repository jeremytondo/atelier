// Package gh drives the GitHub CLI. Its login is the one setup makes, and the
// one the dotfiles and their history watcher use.
package gh

import (
	"context"
	"errors"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jeremytondo/atelier/internal/command"
)

// Host is the GitHub host setup logs in to.
const Host = "github.com"

// RefreshCommand adds scopes to the saved login even when the shell
// supplies its own token.
func RefreshCommand(scopes ...string) string {
	return "`env -u GH_TOKEN -u GITHUB_TOKEN gh auth refresh -h " + Host + " -s " + strings.Join(scopes, ",") + "`"
}

// GH is one gh installation.
type GH struct {
	Path string
	Dir  string
}

// saved selects the machine's login, even when the calling shell has a
// different token or default host. Keep gh's diagnostics off user streams.
func (g GH) saved() command.Streams {
	return command.Streams{Dir: g.Dir, Env: []string{
		"GH_HOST=", "GH_TOKEN=", "GITHUB_TOKEN=", "GH_ENTERPRISE_TOKEN=", "GITHUB_ENTERPRISE_TOKEN=",
		"MISE_AUTO_INSTALL=false",
		"GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "DEBUG=", "GH_DEBUG=", "GH_FORCE_TTY=", "NO_COLOR=1",
	}}
}

// LogIn stores a token as gh's login to github.com. The token goes through
// stdin, never an argument.
func (g GH) LogIn(ctx context.Context, token string) error {
	err := g.saved().WithStdin(strings.NewReader(token+"\n")).Run(ctx, g.Path, "auth", "login", "--hostname", Host, "--with-token")
	if err != nil && ctx.Err() == nil {
		return errors.New("gh couldn't save the login. Check token validity, repo, read:org and gist grants, and access to gh's credential storage, then retry setup")
	}
	return err
}

// output discards diagnostics and any partial stdout on error. Either can
// contain credentials, particularly for gh auth token.
func (g GH) output(ctx context.Context, args ...string) (string, error) {
	var out strings.Builder
	streams := g.saved()
	streams.Stdout = &out
	if err := streams.Run(ctx, g.Path, args...); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

// Token returns the token of gh's login to github.com, wherever gh keeps it:
// in its hosts.yml, or in the system keyring, as on a Mac.
func (g GH) Token(ctx context.Context) (string, error) {
	return g.output(ctx, "auth", "token", "--hostname", Host)
}

// User returns the login gh is logged in as.
func (g GH) User(ctx context.Context) (string, error) {
	return g.output(ctx, "api", "--hostname", Host, "user", "--jq", ".login")
}

// SSHKeys returns the public SSH keys on a GitHub account.
func (g GH) SSHKeys(ctx context.Context, login string) ([]string, error) {
	out, err := g.output(ctx, "api", "--hostname", Host, "users/"+login+"/keys", "--jq", ".[].key")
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
	out, err := g.inspect(ctx, "", "--silent")
	if err != nil {
		return nil, false, err
	}
	scopes, ok = ParseScopes(out)
	return scopes, ok, nil
}

// Grant ties the scopes to the immutable account ID from the same response.
type Grant struct {
	ID     int64
	Scopes []string
}

// Grant inspects a proposed token without saving it, or the saved login if
// token is empty. Only setup needs the account ID to compare two grants.
func (g GH) Grant(ctx context.Context, token string) (Grant, error) {
	out, err := g.inspect(ctx, token, "--jq", ".id")
	if err != nil {
		return Grant{}, err
	}
	_, body, _ := strings.Cut(strings.ReplaceAll(out, "\r\n", "\n"), "\n\n")
	id, err := strconv.ParseInt(strings.TrimSpace(body), 10, 64)
	if err != nil || id <= 0 {
		return Grant{}, errors.New("couldn't verify the GitHub account")
	}
	scopes, _ := ParseScopes(out)
	return Grant{ID: id, Scopes: scopes}, nil
}

// Only the headers and at most one account ID are expected.
type probeOutput struct{ strings.Builder }

func (out *probeOutput) Write(p []byte) (int, error) {
	if out.Len()+len(p) > 64<<10 {
		return 0, errors.New("GitHub response too large")
	}
	return out.Builder.Write(p)
}

var statusLine = regexp.MustCompile(`^HTTP/[0-9]+(\.[0-9]+)? ([0-9]{3})( .*)?$`)

func (g GH) inspect(ctx context.Context, token string, format ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// A nonempty GH_HOST can bypass gh's signed-out check. Name the host
	// explicitly, and override the saved credential only for this request.
	streams := g.saved()
	if token != "" {
		streams.Env = append(streams.Env, "GH_TOKEN="+token)
	}
	var out probeOutput
	streams.Stdout = &out
	args := append([]string{"api", "--hostname", Host, "--include"}, format...)
	err := streams.Run(ctx, g.Path, append(args, "user")...)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	// Keep the status line even when gh exits unsuccessfully.
	line, _, _ := strings.Cut(out.String(), "\n")
	var status string
	if m := statusLine.FindStringSubmatch(strings.TrimSuffix(line, "\r")); m != nil {
		status = m[2]
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return "", err
	}
	if status == "401" || (exit != nil && exit.ExitCode() == 4) {
		return "", ErrLogin
	}
	if err != nil {
		return "", err
	}
	if status != "200" {
		return "", errors.New("unexpected GitHub response")
	}
	return out.String(), nil
}

var scopeName = regexp.MustCompile(`^[a-z0-9_]+(:[a-z0-9_]+)*$`)

// ParseScopes reads the X-OAuth-Scopes header from `gh api --include`'s
// output: a status line and headers, then a blank line and the body.
func ParseScopes(out string) (scopes []string, ok bool) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			break
		}
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			return nil, false
		}
		name, value, found := strings.Cut(line, ":")
		if !found || !strings.EqualFold(name, "X-OAuth-Scopes") {
			continue
		}
		if ok {
			return nil, false
		}
		ok = true
		if strings.TrimSpace(value) == "" {
			continue
		}
		for _, scope := range strings.Split(value, ",") {
			scope = strings.TrimSpace(scope)
			if !scopeName.MatchString(scope) {
				return nil, false
			}
			scopes = append(scopes, scope)
		}
	}
	return scopes, ok
}
