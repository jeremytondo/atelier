package setup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/jeremytondo/atelier/internal/command"
	"github.com/jeremytondo/atelier/internal/integrations/github"
	"github.com/jeremytondo/atelier/internal/integrations/mise"
	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/service"
)

// The fakes log each call to $FAKE_DIR/log, and keep their state as files in
// $FAKE_DIR: gh-installed, core-installed (setup's bootstrap copy of atelier),
// logged-in (holding the token), scopes (its scopes, all of setup's when
// it's missing), no-scopes (a token without scopes), api-fails, gh-keys (the account's SSH keys), zsh,
// tailnet, operator (Tailscale's), serve.json (Tailscale Serve's config),
// serve-fails-PORT (Serve refuses to map PORT), mise-token (the GitHub token
// mise was given), and on a Mac, clt (the
// Command Line Tools' developer directory) and clt-requested. Adopting the
// dotfiles installs the workstation module's atelier and Rex, unless
// no-role-tools is there.
const (
	fakeMise = `#!/bin/sh
echo "mise $*" >>"$FAKE_DIR/log"
[ "$(pwd)" = "$HOME" ] || echo "mise ran in $(pwd)" >>"$FAKE_DIR/log"
case $1 in
version) cat "$FAKE_DIR/mise-version" 2>/dev/null || echo "2026.12.4 linux-x64 (2026-12-01)" ;;
self-update) [ ! -e "$FAKE_DIR/self-update-fails" ] || exit 1; echo "2027.1.0 macos-arm64 (2027-01-02)" >"$FAKE_DIR/mise-version" ;;
ls)
	case $4 in
	gh) installed=$FAKE_DIR/gh-installed ;;
	*) installed=$FAKE_DIR/core-installed ;;
	esac
	if [ -e "$installed" ]; then echo '[{"version":"2.95.0"},{"version":"2.96.0"}]'; else echo '[]'; fi
	;;
install) touch "$FAKE_DIR/gh-installed" ;;
uninstall) rm -f "$FAKE_DIR/core-installed" ;;
exec) echo "$FAKE_DIR/bin/gh" ;;
bootstrap)
	printf %s "$MISE_GITHUB_TOKEN" >"$FAKE_DIR/mise-token"
	if [ "$2" = --adopt ]; then
		mkdir -p "$HOME/.config/mise"
		printf '[history.origin]\nurl = "x"\n' >"$HOME/.config/mise/config.local.toml"
		: >"$HOME/.config/mise/config.toml"
	fi
	if [ ! -e "$FAKE_DIR/no-role-tools" ]; then
		installs=$HOME/.local/share/mise/installs
		mkdir -p "$installs/github-jeremytondo-atelier/global" "$installs/http-rex/latest"
		: >"$installs/github-jeremytondo-atelier/global/atelier"
		: >"$installs/http-rex/latest/rex"
	fi
	;;
esac
`
	fakeGH = `#!/bin/sh
echo "gh $*" >>"$FAKE_DIR/log"
[ -z "$GITHUB_TOKEN$GH_HOST$DEBUG$GH_DEBUG" ] || exit 9
if [ -n "$GH_TOKEN" ]; then
	[ "$*" = "api --hostname github.com --include --jq .id user" ] || exit 9
	[ "$GH_TOKEN" = "gho_new" ] || exit 9
	echo "checking proposed token" >>"$FAKE_DIR/log"
fi
case "$*" in
"auth login --hostname github.com --with-token")
	[ -e "$FAKE_DIR/login-fails" ] && { echo "private-error" >&2; exit 1; }
	cat >"$FAKE_DIR/logged-in" ;;
"auth token --hostname github.com") cat "$FAKE_DIR/logged-in" ;;
"api --hostname github.com user --jq .login") echo octo ;;
"api --hostname github.com users/octo/keys --jq .[].key") [ ! -e "$FAKE_DIR/gh-keys" ] || cat "$FAKE_DIR/gh-keys" ;;
"api --hostname github.com --include "*)
	[ -e "$FAKE_DIR/logged-in" ] || exit 4
	[ "$(cat "$FAKE_DIR/logged-in")" = revoked ] && { echo "HTTP/2.0 401 Unauthorized"; exit 1; }
	prefix=""
	[ -z "$GH_TOKEN" ] || prefix="next-"
	[ -e "$FAKE_DIR/${prefix}api-fails" ] && { echo "private-error" >&2; exit 1; }
	printf 'HTTP/2.0 200 OK\r\n'
	[ -e "$FAKE_DIR/${prefix}no-scopes" ] || printf 'X-Oauth-Scopes: %s\r\n' "$(cat "$FAKE_DIR/${prefix}scopes" 2>/dev/null || echo 'gist, read:org, read:packages, read:project, repo, workflow')"
	printf '\r\n'
	[ "$5" = "--silent" ] || cat "$FAKE_DIR/${prefix}id" 2>/dev/null || echo 42
	;;
*) exit 9 ;;
esac
`
	fakeSudo = `#!/bin/sh
echo "sudo $*" >>"$FAKE_DIR/log"
[ ! -e "$FAKE_DIR/sudo-fails" ] || { echo "sudo: a password is required" >&2; exit 1; }
args="$*"
case $args in
*"tailscale up "*) : >"$FAKE_DIR/tailnet" ;;
esac
case $args in
*"--operator="*) printf %s "${args##*--operator=}" >"$FAKE_DIR/operator" ;;
esac
`
	fakeTailscale = `#!/bin/sh
echo "tailscale $*" >>"$FAKE_DIR/log"
case "$1 $2" in
"status --json")
	state=NeedsLogin
	[ -e "$FAKE_DIR/tailnet" ] && state=Running
	echo "{\"BackendState\": \"$state\"}"
	;;
"debug prefs") echo "{\"OperatorUser\": \"$(cat "$FAKE_DIR/operator" 2>/dev/null)\"}" ;;
"serve status") cat "$FAKE_DIR/serve.json" 2>/dev/null || echo '{}' ;;
"serve --bg")
	if [ -e "$FAKE_DIR/serve-fails-${4#--https=}" ]; then
		echo "serve: permission denied" >&2
		exit 1
	fi
	;;
esac
`
	// The services' systemd and launchd keep running-UNIT and loaded-LABEL:
	// a unit runs once it's restarted or started, and an agent once it's
	// bootstrapped.
	fakeSystemctl = `#!/bin/sh
echo "systemctl $*" >>"$FAKE_DIR/log"
case $2 in
show)
	if [ -e "$FAKE_DIR/running-$4" ]; then
		printf 'LoadState=loaded\nActiveState=active\nSubState=running\n'
	else
		printf 'LoadState=not-found\nActiveState=inactive\nSubState=dead\n'
	fi
	;;
restart) : >"$FAKE_DIR/running-$3" ;;
enable) [ "$3" != --now ] || : >"$FAKE_DIR/running-$4" ;;
esac
`
	fakeLaunchctl = `#!/bin/sh
echo "launchctl $*" >>"$FAKE_DIR/log"
case $1 in
print)
	label=${2##*/}
	if [ ! -e "$FAKE_DIR/loaded-$label" ]; then
		echo "Could not find service \"$label\" in domain for user gui: 1000" >&2
		exit 113
	fi
	printf '%s = {\n\tstate = running\n}\n' "$2"
	;;
bootstrap) label=${3##*/} && : >"$FAKE_DIR/loaded-${label%.plist}" ;;
bootout) rm -f "$FAKE_DIR/loaded-${2##*/}" ;;
esac
`
	fakeGetent = `#!/bin/sh
echo "getent $*" >>"$FAKE_DIR/log"
shell=/bin/bash
[ -e "$FAKE_DIR/zsh" ] && shell=/usr/bin/zsh
echo "tester:x:1000:1000::$HOME:$shell"
`
	// An install that's been requested finishes on the second check after
	// the request, so setup has to wait for it.
	fakeXcodeSelect = `#!/bin/sh
echo "xcode-select $*" >>"$FAKE_DIR/log"
git=$FAKE_DIR/clt/usr/bin/git
case $1 in
--install)
	if [ -e "$FAKE_DIR/clt-install-fails" ]; then
		echo "xcode-select: error: can't install the software" >&2
		exit 1
	fi
	: >"$FAKE_DIR/clt-requested"
	;;
--print-path)
	if [ -e "$FAKE_DIR/clt-requested" ] && [ ! -e "$git" ]; then
		if [ -e "$FAKE_DIR/clt-checked" ]; then
			mkdir -p "${git%/*}" && : >"$git" && chmod +x "$git"
		else
			: >"$FAKE_DIR/clt-checked"
		fi
	fi
	if [ ! -e "$git" ]; then
		echo "xcode-select: error: unable to get active developer directory" >&2
		exit 2
	fi
	echo "$FAKE_DIR/clt"
	;;
esac
`
)

// binRunner runs the service's programs from the fakes' directory only, so
// a test never reaches the machine's own systemctl, launchctl or tailscale.
type binRunner struct{ bin string }

func (r binRunner) Output(ctx context.Context, name string, args ...string) (string, error) {
	return command.Output(ctx, filepath.Join(r.bin, name), args...)
}

func (r binRunner) Run(ctx context.Context, stdout, stderr io.Writer, name string, args ...string) error {
	return command.Streams{Stdout: stdout, Stderr: stderr}.Run(ctx, filepath.Join(r.bin, name), args...)
}

type fixture struct {
	dir  string
	home string
	opts Options
	// svc is the Atelier service setup is given.
	svc service.Config
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	bin := filepath.Join(dir, "bin")
	for _, path := range []string{home, bin, filepath.Join(dir, "linger")} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, script := range map[string]string{
		"mise": fakeMise, "gh": fakeGH, "sudo": fakeSudo, "getent": fakeGetent, "tailscale": fakeTailscale,
		"xcode-select": fakeXcodeSelect, "systemctl": fakeSystemctl, "launchctl": fakeLaunchctl,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("FAKE_DIR", dir)
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	// A token in the environment would be mise's, not gh's.
	for _, name := range []string{"MISE_GITHUB_TOKEN", "GITHUB_API_TOKEN", "GITHUB_TOKEN", "GH_TOKEN"} {
		t.Setenv(name, "")
	}
	f := &fixture{dir: dir, home: home}
	f.svc = service.Config{
		Platform: service.Linux,
		Home:     home,
		UID:      1000,
		Socket:   filepath.Join(dir, "run", "server.sock"),
		Runner:   binRunner{bin},
		ServerStatus: func(context.Context, string) (server.Status, error) {
			return server.Status{}, nil
		},
	}
	f.opts = Options{
		User:      "tester",
		Home:      home,
		Shell:     "/usr/bin/zsh",
		LingerDir: filepath.Join(dir, "linger"),
		MisePath:  filepath.Join(bin, "mise"),
		Service:   func() (service.Config, error) { return f.svc, nil },
		Health:    func(context.Context, string) []string { return nil },
		// The fake tailscale, never the machine's: on a Mac with
		// Tailscale.app, tailscale.Joined runs the app's whatever PATH holds.
		Joined: func(ctx context.Context) (bool, error) {
			out, err := command.Output(ctx, filepath.Join(bin, "tailscale"), "status", "--json")
			if err != nil {
				return false, err
			}
			status, err := tailscale.ParseStatus([]byte(out))
			return status.Running(), err
		},
		Operator: func(ctx context.Context) (string, error) {
			out, err := command.Output(ctx, filepath.Join(bin, "tailscale"), "debug", "prefs")
			if err != nil {
				return "", err
			}
			return tailscale.ParseOperator([]byte(out))
		},
		Streams: command.Streams{Stdout: os.Stderr, Stderr: os.Stderr},
	}
	wait := serviceStartWait
	serviceStartWait = 10 * time.Millisecond
	t.Cleanup(func() { serviceStartWait = wait })
	return f
}

// onTailnet puts the machine on the tailnet, with the owner as Tailscale's
// operator.
func (f *fixture) onTailnet(t *testing.T) {
	t.Helper()
	f.touch(t, filepath.Join(f.dir, "tailnet"), "")
	f.touch(t, filepath.Join(f.dir, "operator"), "tester")
}

// oldServe is the serve.sock the server listened on beside server.sock,
// before it listened on the tailnet itself.
func (f *fixture) oldServe() string {
	return filepath.Join(filepath.Dir(f.svc.Socket), "serve.sock")
}

// serving has Tailscale Serve proxy each port to a socket.
func (f *fixture) serving(t *testing.T, targets map[string]string) {
	t.Helper()
	var tcp, web []string
	for port, socket := range targets {
		tcp = append(tcp, fmt.Sprintf(`%q:{"HTTPS":true}`, port))
		web = append(web, fmt.Sprintf(`"host.tailnet.ts.net:%s":{"Handlers":{"/":{"Proxy":%q}}}`, port, "unix:"+socket))
	}
	f.touch(t, filepath.Join(f.dir, "serve.json"), `{"TCP":{`+strings.Join(tcp, ",")+`},"Web":{`+strings.Join(web, ",")+`}}`)
}

// done makes the machine one that setup finished on, as a workstation.
func (f *fixture) done(t *testing.T) {
	t.Helper()
	f.touch(t, filepath.Join(f.dir, "gh-installed"), "")
	f.touch(t, filepath.Join(f.dir, "logged-in"), "")
	f.touch(t, filepath.Join(f.dir, "zsh"), "")
	f.touch(t, filepath.Join(f.dir, "linger", "tester"), "")
	f.touch(t, filepath.Join(f.home, ".config", "mise", "config.toml"), "")
	f.touch(t, filepath.Join(f.home, ".config", "mise", "config.local.toml"), "[history.origin]\n")
	f.touch(t, filepath.Join(f.home, ".ssh", "authorized_keys"), "ssh-ed25519 AAAA octo\n")
}

func (f *fixture) touch(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// executable makes the file at path one that can run.
func (f *fixture) executable(t *testing.T, path string) {
	t.Helper()
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) log(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dir, "log"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func (f *fixture) read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// fakeUI records what setup shows, and answers prompts in order.
type fakeUI struct {
	shown   []string
	answers []string
}

func (u *fakeUI) Step(name string)       { u.shown = append(u.shown, "==> "+name) }
func (u *fakeUI) Already(message string) { u.shown = append(u.shown, "    "+message) }
func (u *fakeUI) Say(message string)     { u.shown = append(u.shown, message) }
func (u *fakeUI) ShowCode(code github.Code) {
	u.shown = append(u.shown, "code "+code.UserCode+" at "+code.URI())
}

func (u *fakeUI) Ask(prompt string) (string, error) {
	u.shown = append(u.shown, "? "+prompt)
	if len(u.answers) == 0 {
		return "", errors.New("no answer")
	}
	answer := u.answers[0]
	u.answers = u.answers[1:]
	return answer, nil
}

// The calls that start setup on a machine with gh installed and logged in.
var startCalls = []string{
	"mise ls --installed --json gh",
	"mise exec gh@2.96.0 -- sh -c command -v \"$0\" gh",
	"gh api --hostname github.com --include --jq .id user",
	"mise version",
}

func TestRunWithToken(t *testing.T) {
	f := newFixture(t)
	f.opts.TokenStdin = true
	f.opts.Token = "gho_secret"
	// An explicit first login may already have publishing rights.
	f.touch(t, filepath.Join(f.dir, "scopes"), "gist, read:org, repo, workflow, read:project, write:packages")
	f.opts.Dotfiles = "https://github.com/octo/dotfiles"
	f.opts.InstallSkills = func() error {
		if !mise.Adopted(f.home) {
			t.Fatal("installed skills before adopting dotfiles")
		}
		return errors.New("permission denied")
	}
	f.touch(t, filepath.Join(f.dir, "gh-keys"), "ssh-ed25519 AAAA octo\n")
	ui := &fakeUI{}

	if err := Run(context.Background(), f.opts, ui); err != nil {
		t.Fatal(err)
	}

	wantLog := []string{
		"mise ls --installed --json gh",
		"mise install gh@latest",
		"mise ls --installed --json gh",
		"mise exec gh@2.96.0 -- sh -c command -v \"$0\" gh",
		"gh api --hostname github.com --include --jq .id user",
		"gh auth login --hostname github.com --with-token",
		"gh api --hostname github.com --include --silent user",
		"mise version",
		"gh api --hostname github.com user --jq .login",
		"gh api --hostname github.com users/octo/keys --jq .[].key",
		"tailscale status --json",
		"sudo -n loginctl enable-linger tester",
		"getent passwd tester",
		"sudo -n usermod --shell /usr/bin/zsh tester",
		"gh auth token --hostname github.com",
		"mise bootstrap --adopt https://github.com/octo/dotfiles --take-remote-all --yes",
		"systemctl --user daemon-reload",
		"systemctl --user enable atelier.service",
		"systemctl --user restart atelier.service",
		"systemctl --user daemon-reload",
		"systemctl --user enable rex.service",
		"systemctl --user restart rex.service",
	}
	if diff := cmp.Diff(wantLog, f.log(t)); diff != "" {
		t.Errorf("calls (-want +got):\n%s", diff)
	}
	wantShown := []string{
		"==> Install gh",
		"==> Log in to GitHub",
		"==> Check mise's version",
		"    mise 2026.12.4 is new enough",
		"==> Choose the workstation role",
		"==> Add SSH keys",
		"Added the SSH keys on octo's GitHub account.",
		"==> Make tester Tailscale's operator",
		"    this machine isn't on the tailnet, so Tailscale is left for a later run of setup",
		"==> Turn on linger",
		"==> Set the login shell to zsh",
		"==> Adopt the dotfiles",
		"==> Install the Atelier agent skills",
		"Could not install every agent skill. Check atelier skill status. permission denied",
		"==> Install the Atelier server",
		"    this machine isn't on the tailnet, so Tailscale Serve's :8443 is left for a later run of setup",
		"==> Run Rex's server",
		"    this machine isn't on the tailnet, so Tailscale Serve's :7297 is left for a later run of setup",
		"==> Check the services",
		"==> Record that setup is done",
	}
	if diff := cmp.Diff(wantShown, ui.shown); diff != "" {
		t.Errorf("shown (-want +got):\n%s", diff)
	}
	if got := f.read(t, filepath.Join(f.dir, "logged-in")); got != "gho_secret\n" {
		t.Errorf("gh got token %q", got)
	}
	f.read(t, filepath.Join(StateDir(f.home), "setup-done"))
	if got := f.read(t, filepath.Join(f.home, ".config", "mise", "miserc.local.toml")); !strings.Contains(got, "env = [\"workstation\"]\n") {
		t.Errorf("miserc.local.toml = %q", got)
	}
	if got := f.read(t, filepath.Join(f.home, ".ssh", "authorized_keys")); got != "ssh-ed25519 AAAA octo\n" {
		t.Errorf("authorized_keys = %q", got)
	}
	// Follow the workstation's channel even when latest still points to stable.
	unit := f.read(t, filepath.Join(f.home, ".config", "systemd", "user", "atelier.service"))
	if want := "ExecStart=" + f.home + "/.local/share/mise/installs/github-jeremytondo-atelier/global/atelier server run"; !strings.Contains(unit, want) {
		t.Errorf("atelier.service doesn't run %q:\n%s", want, unit)
	}
	if rex := f.read(t, filepath.Join(f.home, ".config", "systemd", "user", "rex.service")); !strings.Contains(rex, "--extra-listen tailnet-serve://%t/rex-serve.sock") {
		t.Errorf("rex.service =\n%s", rex)
	}
}

// TestRunWiresALinuxWorkstation is a bare-metal Atelier OS machine: it joins
// the tailnet with its owner as operator, and both servers go on it.
func TestRunWiresALinuxWorkstation(t *testing.T) {
	f := newFixture(t)
	f.touch(t, filepath.Join(f.dir, "gh-installed"), "")
	f.touch(t, filepath.Join(f.dir, "logged-in"), "gho_secret\n")
	f.touch(t, filepath.Join(f.home, ".ssh", "authorized_keys"), "ssh-ed25519 AAAA octo\n")
	f.opts.Interactive = true
	f.opts.Tailnet = true
	var asked string
	f.opts.Health = func(_ context.Context, role string) []string {
		asked = role
		return []string{"ok  atelier service  atelier.service active"}
	}
	ui := &fakeUI{}

	if err := Run(context.Background(), f.opts, ui); err != nil {
		t.Fatal(err)
	}

	wantLog := append(slices.Clone(startCalls),
		"tailscale status --json",
		"sudo tailscale up --qr --operator=tester",
		"tailscale status --json",
		"tailscale debug prefs",
		"sudo loginctl enable-linger tester",
		"getent passwd tester",
		"sudo usermod --shell /usr/bin/zsh tester",
		"gh auth token --hostname github.com",
		"mise bootstrap --adopt jeremytondo/dotfiles --take-remote-all --yes",
		"tailscale serve status --json",
		"systemctl --user daemon-reload",
		"systemctl --user enable atelier.service",
		"systemctl --user restart atelier.service",
		"systemctl --user daemon-reload",
		"systemctl --user enable rex.service",
		"systemctl --user restart rex.service",
		"tailscale serve status --json",
		"sudo tailscale serve --bg --yes --https=7297 unix:/run/user/1000/rex-serve.sock",
	)
	if diff := cmp.Diff(wantLog, f.log(t)); diff != "" {
		t.Errorf("calls (-want +got):\n%s", diff)
	}
	wantShown := []string{
		"==> Log in to GitHub",
		"    gh is logged in to github.com",
		"==> Check mise's version",
		"    mise 2026.12.4 is new enough",
		"==> Choose the workstation role",
		"==> Add SSH keys",
		"    ~/.ssh/authorized_keys has keys",
		"==> Join the tailnet",
		"==> Make tester Tailscale's operator",
		"    tester is Tailscale's operator",
		"==> Turn on linger",
		"==> Set the login shell to zsh",
		"==> Adopt the dotfiles",
		"==> Install the Atelier server",
		"    Tailscale Serve leaves :8443 to the server's own tailnet listener",
		"==> Run Rex's server",
		"==> Check the services",
		"ok  atelier service  atelier.service active",
		"==> Record that setup is done",
	}
	if diff := cmp.Diff(wantShown, ui.shown); diff != "" {
		t.Errorf("shown (-want +got):\n%s", diff)
	}
	if asked != Workstation {
		t.Errorf("Health was asked about the %q role", asked)
	}
}

func TestMigrateCoreService(t *testing.T) {
	f := newFixture(t)
	f.done(t)
	run := func() {
		t.Helper()
		if err := Run(context.Background(), f.opts, &fakeUI{}); err != nil {
			t.Fatal(err)
		}
	}
	run()
	unit := filepath.Join(f.home, ".config/systemd/user/atelier.service")
	want := f.read(t, unit)
	legacy := strings.Replace(want, "/global/atelier", "/latest/atelier", 1)
	if legacy == want {
		t.Fatal("new unit does not use mise's global link")
	}
	f.touch(t, unit, legacy)
	f.touch(t, filepath.Join(f.dir, "log"), "")
	run()
	run()
	if got := f.read(t, unit); got != want {
		t.Errorf("migrated unit (-want +got):\n%s", cmp.Diff(want, got))
	}
	if calls := strings.Join(f.log(t), "\n"); strings.Count(calls, "systemctl --user restart atelier.service") != 1 {
		t.Errorf("expected exactly one restart during migration, got:\n%s", calls)
	}
}

// TestRunAgainSkipsWhatsDone runs setup on a machine it already set up:
// nothing is redone, neither server is restarted, and Tailscale is left as
// it is.
func TestRunAgainSkipsWhatsDone(t *testing.T) {
	f := newFixture(t)
	f.done(t)
	f.onTailnet(t)
	if err := Run(context.Background(), f.opts, &fakeUI{}); err != nil {
		t.Fatal(err)
	}
	f.serving(t, map[string]string{"7297": "/run/user/1000/rex-serve.sock"})
	if err := os.Remove(filepath.Join(f.dir, "log")); err != nil {
		t.Fatal(err)
	}
	ui := &fakeUI{}

	if err := Run(context.Background(), f.opts, ui); err != nil {
		t.Fatal(err)
	}

	wantLog := append(slices.Clone(startCalls),
		"tailscale status --json",
		"tailscale debug prefs",
		"getent passwd tester",
		"gh auth token --hostname github.com",
		"mise bootstrap --yes",
		"tailscale serve status --json",
		// A restart would cut short what the server is doing.
		"systemctl --user enable --now atelier.service",
		// A restart would start the programs in Rex's sessions over.
		"systemctl --user enable --now rex.service",
		"tailscale serve status --json",
	)
	if diff := cmp.Diff(wantLog, f.log(t)); diff != "" {
		t.Errorf("calls (-want +got):\n%s", diff)
	}
	wantShown := []string{
		"==> Log in to GitHub",
		"    gh is logged in to github.com",
		"==> Check mise's version",
		"    mise 2026.12.4 is new enough",
		"==> Choose the workstation role",
		"    ~/.config/mise/miserc.local.toml chooses it",
		"==> Add SSH keys",
		"    ~/.ssh/authorized_keys has keys",
		"==> Make tester Tailscale's operator",
		"    tester is Tailscale's operator",
		"==> Turn on linger",
		"    linger is on",
		"==> Set the login shell to zsh",
		"    the login shell is zsh",
		"==> Adopt the dotfiles",
		"    the dotfiles are adopted; bootstrapping again",
		"==> Install the Atelier server",
		"    Tailscale Serve leaves :8443 to the server's own tailnet listener",
		"    atelier.service is installed",
		"==> Run Rex's server",
		"    rex.service is installed",
		"    Tailscale Serve's :7297 points at /run/user/1000/rex-serve.sock",
		"==> Check the services",
		"==> Record that setup is done",
	}
	if diff := cmp.Diff(wantShown, ui.shown); diff != "" {
		t.Errorf("shown (-want +got):\n%s", diff)
	}
}

// TestRunPutsBackWhatDrifted runs setup again on a machine that joined the
// tailnet some other way, as a VM does, or lost its operator or Rex's Serve
// mapping: setup sets them.
func TestRunPutsBackWhatDrifted(t *testing.T) {
	f := newFixture(t)
	f.done(t)
	f.touch(t, filepath.Join(f.dir, "tailnet"), "")
	ui := &fakeUI{}

	if err := Run(context.Background(), f.opts, ui); err != nil {
		t.Fatal(err)
	}

	log := f.log(t)
	for _, want := range []string{
		"sudo -n tailscale set --operator=tester",
		"sudo -n tailscale serve --bg --yes --https=7297 unix:/run/user/1000/rex-serve.sock",
	} {
		if !slices.Contains(log, want) {
			t.Errorf("setup didn't run %q; it ran:\n%s", want, strings.Join(log, "\n"))
		}
	}
	if got := f.read(t, filepath.Join(f.dir, "operator")); got != "tester" {
		t.Errorf("Tailscale's operator = %q", got)
	}
}

// TestRunTurnsOffTheOldServe turns off a Tailscale Serve :8443 that still
// points at serve.sock, as root, so the server's own listener gets the
// tailnet's connections.
func TestRunTurnsOffTheOldServe(t *testing.T) {
	f := newFixture(t)
	f.done(t)
	f.onTailnet(t)
	f.serving(t, map[string]string{"8443": f.oldServe(), "7297": "/run/user/1000/rex-serve.sock"})
	ui := &fakeUI{}

	if err := Run(context.Background(), f.opts, ui); err != nil {
		t.Fatal(err)
	}
	log := f.log(t)
	off := slices.Index(log, "sudo -n tailscale serve --https=8443 off")
	if off < 0 {
		t.Errorf("setup didn't turn off :8443; it ran:\n%s", strings.Join(log, "\n"))
	}
	// The server binds :8443 when it starts, so Serve lets go of it first.
	if start := slices.IndexFunc(log, func(call string) bool { return strings.Contains(call, "atelier.service") }); start >= 0 && start < off {
		t.Errorf("setup started the server before turning off :8443; it ran:\n%s", strings.Join(log, "\n"))
	}
	if !slices.Contains(ui.shown, "Turned off Tailscale Serve's :8443, which pointed at serve.sock: the server listens on the tailnet itself now.") {
		t.Errorf("shown = %q", ui.shown)
	}
}

// TestRunLeavesOthersServeMappings never turns off a :8443 Tailscale Serve
// proxies somewhere other than serve.sock, though it keeps the tailnet from
// the server.
func TestRunLeavesOthersServeMappings(t *testing.T) {
	f := newFixture(t)
	f.done(t)
	f.onTailnet(t)
	f.serving(t, map[string]string{"8443": "/elsewhere.sock"})

	err := Run(context.Background(), f.opts, &fakeUI{})
	var step *StepError
	if !errors.As(err, &step) || step.Step != "Install the Atelier server" || !strings.Contains(err.Error(), "serves / -> unix:/elsewhere.sock") {
		t.Fatalf("Run() = %v, want the server's step to refuse the taken port", err)
	}
	for _, call := range f.log(t) {
		if strings.Contains(call, "--https=8443") {
			t.Errorf("setup ran %q", call)
		}
	}
	if _, err := os.Stat(filepath.Join(StateDir(f.home), "setup-done")); !errors.Is(err, os.ErrNotExist) {
		t.Error("setup recorded that it's done")
	}
}

func TestRunWithoutRex(t *testing.T) {
	f := newFixture(t)
	f.done(t)
	f.touch(t, filepath.Join(f.dir, "no-role-tools"), "")
	f.touch(t, coreBinary(f.home), "")
	ui := &fakeUI{}

	if err := Run(context.Background(), f.opts, ui); err != nil {
		t.Fatal(err)
	}
	want := []string{"==> Run Rex's server", "Rex isn't installed at " + service.RexBinary(f.home) + ", so its server is left for a later run of setup; the workstation module installs it as http:rex."}
	if i := slices.Index(ui.shown, want[0]); i < 0 || !slices.Equal(ui.shown[i:i+2], want) {
		t.Errorf("shown = %q, want %q", ui.shown, want)
	}
	for _, call := range f.log(t) {
		if strings.Contains(call, "rex") {
			t.Errorf("setup ran %q without Rex", call)
		}
	}
}

func TestRunWithoutTheWorkstationsAtelier(t *testing.T) {
	f := newFixture(t)
	f.done(t)
	f.touch(t, filepath.Join(f.dir, "no-role-tools"), "")

	err := Run(context.Background(), f.opts, &fakeUI{})
	var step *StepError
	if !errors.As(err, &step) || step.Step != "Install the Atelier server" || !strings.Contains(err.Error(), coreBinary(f.home)) {
		t.Fatalf("Run() = %v, want the server's step to name the missing atelier", err)
	}
}

func TestRunChoosesTheRole(t *testing.T) {
	for _, tt := range []struct {
		name     string
		macOS    bool
		role     string
		recorded string
		want     string
		wantSaid string
	}{
		{name: "Linux", want: "env = [\"workstation\"]\n"},
		{name: "Linux, named", role: Workstation, want: "env = [\"workstation\"]\n"},
		{name: "a Mac", macOS: true, want: "env = [\"desktop\"]\n"},
		{name: "a Mac, named", macOS: true, role: Desktop, want: "env = [\"desktop\"]\n"},
		{
			name: "another role", recorded: "env = [\"desktop\", \"work\"]\n",
			want:     "env = [\"workstation\", \"work\"]\n",
			wantSaid: "This machine was a desktop. What that role's module installed stays until `mise bootstrap unapply desktop` removes it.",
		},
		{name: "other modules", recorded: "env = [\"work\"]\n", want: "env = [\"workstation\", \"work\"]\n"},
		{
			name: "both roles", recorded: "env = [\n  'desktop',\n  'workstation',\n]\n",
			want:     "env = [\"workstation\"]\n",
			wantSaid: "This machine was a desktop. What that role's module installed stays until `mise bootstrap unapply desktop` removes it.",
		},
		{
			name: "mise's own settings", recorded: "[settings]\nexperimental = true\n",
			want: "env = [\"workstation\"]\n[settings]\nexperimental = true\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			if tt.macOS {
				f = macFixture(t)
			}
			f.opts.Role = tt.role
			if tt.recorded != "" {
				f.touch(t, filepath.Join(f.home, ".config", "mise", "miserc.local.toml"), tt.recorded)
			}
			ui := &fakeUI{}

			// Only the role's step, as the rest needs a whole machine.
			role, err := chooseRole(f.opts)
			if err != nil {
				t.Fatal(err)
			}
			s := &setup{opts: f.opts, ui: ui, role: role}
			if err := s.writeRole(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := f.read(t, filepath.Join(f.home, ".config", "mise", "miserc.local.toml")); !strings.HasSuffix(got, tt.want) {
				t.Errorf("miserc.local.toml = %q, want it to end %q", got, tt.want)
			}
			if tt.wantSaid != "" && !slices.Contains(ui.shown, tt.wantSaid) {
				t.Errorf("shown %q, want %q", ui.shown, tt.wantSaid)
			}
		})
	}
}

func TestRunRefusesARoleTheMachineCantTake(t *testing.T) {
	for _, tt := range []struct {
		macOS bool
		role  string
		want  string
	}{
		{false, Desktop, "a desktop is a Mac"},
		{true, Workstation, "a Mac is a desktop"},
		{false, "lab", `there's no "lab" role`},
		{true, "lab", `there's no "lab" role`},
	} {
		f := newFixture(t)
		if tt.macOS {
			f = macFixture(t)
		}
		f.opts.Role = tt.role
		err := Run(context.Background(), f.opts, &fakeUI{})
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("Run() as %s (macOS %v) = %v, want %q", tt.role, tt.macOS, err, tt.want)
		}
		if log := f.log(t); log != nil {
			t.Errorf("setup ran %q before refusing", log)
		}
	}
}

func TestRunStopsWithoutToken(t *testing.T) {
	f := newFixture(t)
	f.opts.TokenStdin = true

	err := Run(context.Background(), f.opts, &fakeUI{})
	var step *StepError
	if !errors.As(err, &step) || step.Step != "Log in to GitHub" {
		t.Fatalf("Run() = %v, want a failed login", err)
	}
	if _, err := os.Stat(filepath.Join(StateDir(f.home), "setup-done")); !errors.Is(err, os.ErrNotExist) {
		t.Error("setup recorded that it's done")
	}
}

func TestRunWhileInProgress(t *testing.T) {
	f := newFixture(t)
	state := StateDir(f.home)
	if err := os.MkdirAll(state, 0o755); err != nil {
		t.Fatal(err)
	}
	unlock, err := lock(filepath.Join(state, "setup.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	if err := Run(context.Background(), f.opts, &fakeUI{}); !errors.Is(err, ErrInProgress) {
		t.Fatalf("Run() = %v, want ErrInProgress", err)
	}
	if log := f.log(t); log != nil {
		t.Errorf("setup ran %q while another run held the lock", log)
	}
}

func TestRunDeviceLogin(t *testing.T) {
	f := newFixture(t)
	f.touch(t, filepath.Join(f.dir, "scopes"), "gist, read:org, read:project, repo, workflow")
	f.touch(t, filepath.Join(f.dir, "gh-installed"), "")
	polls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil || r.Form.Get("client_id") != github.ClientID {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/login/device/code":
			fmt.Fprint(w, `{"device_code":"dev","user_code":"ABCD-1234","verification_uri":"https://github.com/login/device","expires_in":60,"interval":0}`)
		case "/login/oauth/access_token":
			if polls++; polls == 1 {
				fmt.Fprint(w, `{"error":"authorization_pending"}`)
				return
			}
			fmt.Fprint(w, `{"access_token":"gho_device"}`)
		}
	}))
	defer server.Close()
	f.opts.Interactive = true
	f.opts.GitHub = github.DeviceFlow{BaseURL: server.URL, Client: server.Client()}
	ui := &fakeUI{}

	if err := Run(context.Background(), f.opts, ui); err != nil {
		t.Fatal(err)
	}

	if got := f.read(t, filepath.Join(f.dir, "logged-in")); got != "gho_device\n" {
		t.Errorf("gh got token %q", got)
	}
	want := []string{
		"==> Log in to GitHub",
		"code ABCD-1234 at https://github.com/login/device",
		"The token lacks read:packages. Run `env -u GH_TOKEN -u GITHUB_TOKEN gh auth refresh -h github.com -s read:packages`.",
		"==> Check mise's version",
		"    mise 2026.12.4 is new enough",
		"==> Choose the workstation role",
		"==> Add SSH keys",
		"GitHub has no SSH keys for octo. Add one there, then run setup again to use it here.",
	}
	if diff := cmp.Diff(want, ui.shown[:len(want)]); diff != "" {
		t.Errorf("shown (-want +got):\n%s", diff)
	}
	// Setup asks nothing more: the dotfiles are the owner's.
	if !slices.Contains(f.log(t), "mise bootstrap --adopt jeremytondo/dotfiles --take-remote-all --yes") {
		t.Errorf("setup didn't adopt jeremytondo/dotfiles: %q", f.log(t))
	}
}

// deviceServer answers every poll for a device code with reply, and records
// the scopes asked for in scope.
func deviceServer(t *testing.T, reply string) (flow github.DeviceFlow, scope *string) {
	t.Helper()
	scope = new(string)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.URL.Path {
		case "/login/device/code":
			*scope = r.Form.Get("scope")
			fmt.Fprint(w, `{"device_code":"dev","user_code":"ABCD-1234","verification_uri":"https://github.com/login/device","expires_in":60,"interval":0}`)
		case "/login/oauth/access_token":
			fmt.Fprint(w, reply)
		}
	}))
	t.Cleanup(server.Close)
	return github.DeviceFlow{BaseURL: server.URL, Client: server.Client()}, scope
}

// TestRunLogsInAgainForMissingScopes is a machine logged in before setup
// asked for read:packages: running setup again logs in again, with every scope,
// keeping one added by hand.
func TestRunLogsInAgainForMissingScopes(t *testing.T) {
	f := newFixture(t)
	t.Setenv("GH_TOKEN", "override")
	t.Setenv("GITHUB_TOKEN", "override")
	t.Setenv("GH_HOST", "elsewhere.invalid")
	t.Setenv("DEBUG", "api")
	t.Setenv("GH_DEBUG", "api")
	f.done(t)
	f.touch(t, filepath.Join(f.dir, "logged-in"), "gho_old\n")
	f.touch(t, filepath.Join(f.dir, "scopes"), "delete_repo, gist, read:org, read:project, repo, workflow")
	f.touch(t, filepath.Join(f.dir, "next-scopes"), "delete_repo, gist, read:org, read:project, repo, workflow, read:packages")
	f.opts.Interactive = true
	var scope *string
	f.opts.GitHub, scope = deviceServer(t, `{"access_token":"gho_new"}`)
	ui := &fakeUI{}

	if err := Run(context.Background(), f.opts, ui); err != nil {
		t.Fatal(err)
	}

	if got := f.read(t, filepath.Join(f.dir, "logged-in")); got != "gho_new\n" {
		t.Errorf("gh got token %q", got)
	}
	if want := "repo read:org gist workflow read:project read:packages delete_repo"; *scope != want {
		t.Errorf("asked for scope %q, want %q", *scope, want)
	}
	want := []string{
		"==> Log in to GitHub",
		"gh's login lacks read:packages, so log in again.",
		"code ABCD-1234 at https://github.com/login/device",
		"==> Check mise's version",
	}
	if diff := cmp.Diff(want, ui.shown[:len(want)]); diff != "" {
		t.Errorf("shown (-want +got):\n%s", diff)
	}
}

// TestRunKeepsTheLoginWhenANewOneFails is a login made again for its scopes
// that doesn't finish: setup keeps the old one and goes on.
func TestRunKeepsTheLoginWhenANewOneFails(t *testing.T) {
	hint := "Add the missing scopes with `env -u GH_TOKEN -u GITHUB_TOKEN gh auth refresh -h github.com -s workflow,read:project,read:packages`."
	for _, tt := range []struct {
		name  string
		reply string
		want  []string
	}{
		{
			name:  "declined",
			reply: `{"error":"access_denied"}`,
			want: []string{
				"code ABCD-1234 at https://github.com/login/device",
				"The new login didn't finish, so the old one is kept: the login was cancelled on GitHub. " + hint,
			},
		},
		{
			name:  "expired, with no new code",
			reply: `{"error":"expired_token"}`,
			want: []string{
				"code ABCD-1234 at https://github.com/login/device",
				"The code expired.",
				"? Press Enter for a new code, or Ctrl-C to stop. ",
				"The new login didn't finish, so the old one is kept: no answer. " + hint,
			},
		},
		{
			name:  "no code",
			reply: "",
			want: []string{
				"The new login didn't finish, so the old one is kept: requesting a device code: /login/device/code: 500 Internal Server Error. " + hint,
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.done(t)
			f.touch(t, filepath.Join(f.dir, "logged-in"), "gho_old\n")
			f.touch(t, filepath.Join(f.dir, "scopes"), "gist, read:org, repo")
			f.opts.Interactive = true
			if tt.reply == "" {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					http.Error(w, "unavailable", http.StatusInternalServerError)
				}))
				t.Cleanup(server.Close)
				f.opts.GitHub = github.DeviceFlow{BaseURL: server.URL, Client: server.Client()}
			} else {
				f.opts.GitHub, _ = deviceServer(t, tt.reply)
			}
			ui := &fakeUI{}

			if err := Run(context.Background(), f.opts, ui); err != nil {
				t.Fatal(err)
			}

			if got := f.read(t, filepath.Join(f.dir, "logged-in")); got != "gho_old\n" {
				t.Errorf("gh got token %q", got)
			}
			want := append([]string{"==> Log in to GitHub", "gh's login lacks workflow, read:project, read:packages, so log in again."}, tt.want...)
			want = append(want, "==> Check mise's version")
			if diff := cmp.Diff(want, ui.shown[:len(want)]); diff != "" {
				t.Errorf("shown (-want +got):\n%s", diff)
			}
			if last := ui.shown[len(ui.shown)-1]; last != "==> Record that setup is done" {
				t.Errorf("setup stopped at %q", last)
			}
		})
	}
}

// TestRunStopsWhenALoginMadeAgainIsCancelled is setup cancelled during a
// login made again for its scopes: it stops instead of going on, and keeps
// the old login.
func TestRunStopsWhenALoginMadeAgainIsCancelled(t *testing.T) {
	f := newFixture(t)
	f.done(t)
	f.touch(t, filepath.Join(f.dir, "logged-in"), "gho_old\n")
	f.touch(t, filepath.Join(f.dir, "scopes"), "gist, read:org, repo")
	f.opts.Interactive = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		http.Error(w, "unavailable", http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	f.opts.GitHub = github.DeviceFlow{BaseURL: server.URL, Client: server.Client()}
	ui := &fakeUI{}

	if err := Run(ctx, f.opts, ui); err == nil {
		t.Fatal("Run succeeded after it was cancelled")
	}

	if got := f.read(t, filepath.Join(f.dir, "logged-in")); got != "gho_old\n" {
		t.Errorf("gh got token %q", got)
	}
	for _, line := range ui.shown {
		if line == "==> Check mise's version" {
			t.Errorf("setup went on after it was cancelled: %q", ui.shown)
		}
	}
}

// TestRunKeepsALogin covers the logins setup keeps as they are.
func TestRunKeepsALogin(t *testing.T) {
	for _, tt := range []struct {
		name  string
		state map[string]string
		// Interactive is false, so a device login would show a code.
		tokenStdin bool
		want       []string
	}{
		{
			name:  "all the scopes",
			state: map[string]string{},
			want:  []string{"    gh is logged in to github.com"},
		},
		{
			name:  "broader scopes",
			state: map[string]string{"scopes": "admin:org, gist, project, repo, workflow, write:packages"},
			want:  []string{"    gh is logged in to github.com"},
		},
		{
			name:  "a fine-grained token",
			state: map[string]string{"no-scopes": ""},
			want:  []string{"Couldn't read the token's scopes; kept the login."},
		},
		{
			name:  "malformed grant",
			state: map[string]string{"scopes": "gist, repo write:packages"},
			want:  []string{"Couldn't read the token's scopes; kept the login."},
		},
		{
			name:  "no scopes listed",
			state: map[string]string{"scopes": ""},
			want:  []string{"Couldn't read the token's scopes; kept the login."},
		},
		{
			name:       "GitHub can't be reached",
			state:      map[string]string{"api-fails": "", "scopes": "repo"},
			tokenStdin: true,
			want:       []string{"Couldn't check the token's scopes; kept the login."},
		},
		{
			name:  "no one to approve a new one",
			state: map[string]string{"scopes": "gist, read:org, repo"},
			want:  []string{"gh's login lacks workflow, read:project, read:packages. Run setup at a terminal to log in again, or add them with `env -u GH_TOKEN -u GITHUB_TOKEN gh auth refresh -h github.com -s workflow,read:project,read:packages`."},
		},
		{
			name:       "no token on standard input",
			state:      map[string]string{"scopes": "gist, read:org, repo"},
			tokenStdin: true,
			want:       []string{"gh's login lacks workflow, read:project, read:packages, and there's no token on standard input, so the login is kept. Add them with `env -u GH_TOKEN -u GITHUB_TOKEN gh auth refresh -h github.com -s workflow,read:project,read:packages`."},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.done(t)
			f.touch(t, filepath.Join(f.dir, "logged-in"), "gho_old\n")
			for name, content := range tt.state {
				f.touch(t, filepath.Join(f.dir, name), content)
			}
			f.opts.TokenStdin = tt.tokenStdin
			if _, offline := tt.state["api-fails"]; offline {
				f.opts.Token = "gho_new"
			}
			// A device login would fail the run.
			f.opts.GitHub = github.DeviceFlow{BaseURL: "http://127.0.0.1:0"}
			ui := &fakeUI{}

			if err := Run(context.Background(), f.opts, ui); err != nil {
				t.Fatal(err)
			}

			if got := f.read(t, filepath.Join(f.dir, "logged-in")); got != "gho_old\n" {
				t.Errorf("gh got token %q", got)
			}
			if slices.Contains(f.log(t), "checking proposed token") {
				t.Fatal("attempted a replacement without confirmed missing grants")
			}
			want := append(append([]string{"==> Log in to GitHub"}, tt.want...), "==> Check mise's version")
			if diff := cmp.Diff(want, ui.shown[:len(want)]); diff != "" {
				t.Errorf("shown (-want +got):\n%s", diff)
			}
		})
	}
}

// Both login paths have to prove the new account and grants before writing.
func TestRunChecksReplacement(t *testing.T) {
	const base = "gist, read:org, repo, workflow, read:project"
	const initial = base + ", delete_repo"
	const full = initial + ", read:packages"
	const publisher = "gist, read:org, repo, read:project, write:packages"
	for _, tc := range []struct {
		name, previous, file, value, reason string
	}{
		{"missing required", initial, "next-scopes", initial, "doesn't cover"},
		{"drops existing", initial, "next-scopes", base + ", read:packages", "doesn't cover"},
		{"new delete_repo", base, "next-scopes", full, "unrequested"},
		{"new publisher", initial, "next-scopes", initial + ", write:packages", "unrequested"},
		{"new admin", initial, "next-scopes", full + ", admin:org", "unrequested"},
		{"new project write", initial, "next-scopes", full + ", project", "unrequested"},
		{"unreported", initial, "next-no-scopes", "", "couldn't verify"},
		{"malformed", initial, "next-scopes", full + ", repo write:packages", "couldn't verify"},
		{"offline", initial, "next-api-fails", "", "couldn't verify"},
		{"different account", initial, "next-id", "43", "different GitHub account"},
		{"unknown account", initial, "next-id", "null", "couldn't verify"},
		{"complete", initial, "next-scopes", full, ""},
		{"implied by repo", initial, "next-scopes", full + ", repo:status", ""},
		{"existing publisher", publisher, "next-scopes", publisher + ", workflow", ""},
	} {
		for _, source := range []string{"stdin", "device"} {
			t.Run(tc.name+"/"+source, func(t *testing.T) {
				f := newFixture(t)
				f.done(t)
				f.touch(t, filepath.Join(f.dir, "logged-in"), "gho_old")
				f.touch(t, filepath.Join(f.dir, "scopes"), tc.previous)
				f.touch(t, filepath.Join(f.dir, "next-scopes"), full)
				f.touch(t, filepath.Join(f.dir, tc.file), tc.value)
				if source == "stdin" {
					f.opts.TokenStdin, f.opts.Token = true, "gho_new"
				} else {
					f.opts.Interactive = true
					f.opts.GitHub, _ = deviceServer(t, `{"access_token":"gho_new"}`)
				}
				ui := &fakeUI{}
				if err := Run(t.Context(), f.opts, ui); err != nil {
					t.Fatal(err)
				}
				log := f.log(t)
				shown := strings.Join(ui.shown, "\n")
				if !slices.Contains(log, "checking proposed token") || strings.Contains(shown, "private-error") ||
					strings.Contains(shown+strings.Join(log, " "), "gho_new") || strings.Contains(shown, "delete_repo") {
					t.Fatalf("unsafe or missing token probe: %q %q", log, shown)
				}
				want := "gho_new\n"
				if tc.reason != "" {
					want = "gho_old"
					if slices.Contains(log, "gh auth login --hostname github.com --with-token") ||
						!strings.Contains(shown, tc.reason) || !strings.Contains(shown, "gh auth refresh -h github.com -s read:packages") {
						t.Fatalf("replacement wasn't safely rejected: %q %q", log, shown)
					}
				}
				if got := f.read(t, filepath.Join(f.dir, "logged-in")); got != want {
					t.Errorf("saved token %q, want %q", got, want)
				}
			})
		}
	}
}

func TestRunRevokedLogin(t *testing.T) {
	f := newFixture(t)
	f.done(t)
	f.touch(t, filepath.Join(f.dir, "logged-in"), "revoked")
	f.opts.TokenStdin, f.opts.Token = true, "gho_new"
	if err := Run(t.Context(), f.opts, &fakeUI{}); err != nil {
		t.Fatal(err)
	}
	if got := f.read(t, filepath.Join(f.dir, "logged-in")); got != "gho_new\n" {
		t.Fatal("401 did not trigger a new login")
	}
}

func TestRunLoginFailure(t *testing.T) {
	f := newFixture(t)
	f.touch(t, filepath.Join(f.dir, "login-fails"), "")
	f.opts.TokenStdin, f.opts.Token = true, "gho_new"
	err := Run(t.Context(), f.opts, &fakeUI{})
	if err == nil || !strings.Contains(err.Error(), "credential storage") ||
		strings.Contains(err.Error(), "private-error") || strings.Contains(err.Error(), "gho_new") {
		t.Fatalf("unexpected login error: %v", err)
	}
}

// TestRunWithTokenUncheckedScopes is a token handed over whose scopes can't
// be checked: setup logs in with it, and says so, without claiming to keep
// a login.
func TestRunWithTokenUncheckedScopes(t *testing.T) {
	f := newFixture(t)
	f.touch(t, filepath.Join(f.dir, "gh-installed"), "")
	f.touch(t, filepath.Join(f.dir, "api-fails"), "")
	f.touch(t, filepath.Join(f.home, ".ssh", "authorized_keys"), "ssh-ed25519 AAAA octo\n")
	f.opts.TokenStdin = true
	f.opts.Token = "gho_handed"
	ui := &fakeUI{}

	if err := Run(context.Background(), f.opts, ui); err != nil {
		t.Fatal(err)
	}

	want := []string{
		"==> Log in to GitHub",
		"Couldn't check the token's scopes. Run `atelier doctor` to check package access later.",
		"==> Check mise's version",
	}
	if diff := cmp.Diff(want, ui.shown[:len(want)]); diff != "" {
		t.Errorf("shown (-want +got):\n%s", diff)
	}
}

func TestRunJoinsTailnet(t *testing.T) {
	for _, tt := range []struct {
		name        string
		joined      bool
		interactive bool
		wantCalls   []string
		wantShown   []string
	}{
		{
			name:        "joins",
			interactive: true,
			wantCalls:   []string{"tailscale status --json", "sudo tailscale up --qr --operator=tester"},
			wantShown:   []string{"==> Join the tailnet"},
		},
		{
			name:        "already on it",
			joined:      true,
			interactive: true,
			wantCalls:   []string{"tailscale status --json"},
			wantShown:   []string{"==> Join the tailnet", "    this machine is on the tailnet"},
		},
		{
			name:      "no one to approve it",
			wantCalls: []string{"tailscale status --json"},
			wantShown: []string{"==> Join the tailnet", "No one is here to approve it, so join later with `sudo tailscale up --qr`, then run setup again."},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.touch(t, filepath.Join(f.dir, "gh-installed"), "")
			f.touch(t, filepath.Join(f.dir, "logged-in"), "")
			if tt.joined {
				f.onTailnet(t)
			}
			f.touch(t, filepath.Join(f.home, ".ssh", "authorized_keys"), "ssh-ed25519 AAAA octo\n")
			f.opts.Interactive = tt.interactive
			f.opts.Tailnet = true
			ui := &fakeUI{}

			if err := Run(context.Background(), f.opts, ui); err != nil {
				t.Fatal(err)
			}

			// After the SSH keys, and before the operator.
			log := f.log(t)
			if diff := cmp.Diff(tt.wantCalls, log[len(startCalls):len(startCalls)+len(tt.wantCalls)]); diff != "" {
				t.Errorf("calls (-want +got):\n%s", diff)
			}
			i := slices.Index(ui.shown, "==> Join the tailnet")
			if i < 0 || i+len(tt.wantShown) >= len(ui.shown) {
				t.Fatalf("shown = %q", ui.shown)
			}
			if prev := ui.shown[i-1]; prev != "    ~/.ssh/authorized_keys has keys" {
				t.Errorf("the step before = %q", prev)
			}
			if diff := cmp.Diff(tt.wantShown, ui.shown[i:i+len(tt.wantShown)]); diff != "" {
				t.Errorf("shown (-want +got):\n%s", diff)
			}
			if next := ui.shown[i+len(tt.wantShown)]; next != "==> Make tester Tailscale's operator" {
				t.Errorf("next step = %q", next)
			}
		})
	}
}

func TestRunWithoutSSHKeysOnGitHub(t *testing.T) {
	f := newFixture(t)
	f.touch(t, filepath.Join(f.dir, "gh-installed"), "")
	f.touch(t, filepath.Join(f.dir, "logged-in"), "")
	ui := &fakeUI{}

	if err := Run(context.Background(), f.opts, ui); err != nil {
		t.Fatal(err)
	}
	want := []string{"==> Add SSH keys", "GitHub has no SSH keys for octo. Add one there, then run setup again to use it here."}
	if diff := cmp.Diff(want, ui.shown[5:7]); diff != "" {
		t.Errorf("shown (-want +got):\n%s", diff)
	}
	if _, err := os.Stat(filepath.Join(f.home, ".ssh", "authorized_keys")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("setup wrote authorized_keys with no keys: %v", err)
	}
}

// macFixture is a Mac's fixture, with no SSH keys to add, and no linger or
// login shell to set. Atelier.app is installed, as the desktop module
// installs it, with its atelier linked into Homebrew's bin, and so is
// install.sh's bootstrap copy of atelier.
func macFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.opts.MacOS = true
	f.opts.Shell = ""
	f.opts.LingerDir = ""
	f.svc.Platform = service.MacOS
	f.svc.Socket = filepath.Join(f.home, "Library", "Application Support", "Atelier", "server.sock")
	f.svc.AppPath = filepath.Join(f.dir, "Atelier.app")
	f.touch(t, filepath.Join(f.svc.AppPath, service.AppAgentPath), "<plist/>")
	helper := filepath.Join(f.svc.AppPath, "Contents", "Helpers", "atelier")
	f.touch(t, helper, "")
	brew := filepath.Join(f.dir, "homebrew", "bin")
	if err := os.MkdirAll(brew, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(helper, filepath.Join(brew, "atelier")); err != nil {
		t.Fatal(err)
	}
	saved := homebrewBin
	homebrewBin = brew
	t.Cleanup(func() { homebrewBin = saved })
	f.touch(t, filepath.Join(f.dir, "core-installed"), "")
	poll := commandLineToolsPoll
	commandLineToolsPoll = time.Millisecond
	t.Cleanup(func() { commandLineToolsPoll = poll })
	return f
}

// cltInstalled gives the Mac its Command Line Tools.
func (f *fixture) cltInstalled(t *testing.T) {
	t.Helper()
	f.touch(t, filepath.Join(f.dir, "clt", "usr", "bin", "git"), "")
	f.executable(t, filepath.Join(f.dir, "clt", "usr", "bin", "git"))
}

// TestRunOnMacOS sets up a desktop Mac: only Atelier.app's atelier is left,
// and Tailscale Serve leaves :8443 to the server the app runs. A Mac's
// Tailscale app takes no operator.
func TestRunOnMacOS(t *testing.T) {
	f := macFixture(t)
	f.touch(t, filepath.Join(f.dir, "gh-installed"), "")
	f.touch(t, filepath.Join(f.dir, "tailnet"), "")
	f.opts.TokenStdin = true
	f.opts.Token = "gho_secret"
	f.touch(t, filepath.Join(f.dir, "gh-keys"), "ssh-ed25519 AAAA octo\n")
	ui := &fakeUI{}

	if err := Run(context.Background(), f.opts, ui); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(f.home, ".ssh", "authorized_keys")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("setup added SSH keys on a Mac: %v", err)
	}

	wantLog := []string{
		"mise ls --installed --json gh",
		"mise exec gh@2.96.0 -- sh -c command -v \"$0\" gh",
		"xcode-select --print-path",
		"xcode-select --install",
		"xcode-select --print-path",
		"xcode-select --print-path",
		"gh api --hostname github.com --include --jq .id user",
		"gh auth login --hostname github.com --with-token",
		"gh api --hostname github.com --include --silent user",
		"mise version",
		"gh auth token --hostname github.com",
		"mise bootstrap --adopt jeremytondo/dotfiles --take-remote-all --yes",
		"mise ls --installed --json github:jeremytondo/atelier",
		"mise uninstall --all github:jeremytondo/atelier",
		"tailscale status --json",
		"tailscale serve status --json",
	}
	if diff := cmp.Diff(wantLog, f.log(t)); diff != "" {
		t.Errorf("calls (-want +got):\n%s", diff)
	}
	// A Mac's gh keeps its login in the Keychain, where mise's git can't find it.
	if got := f.read(t, filepath.Join(f.dir, "mise-token")); got != "gho_secret" {
		t.Errorf("mise was given the token %q, want gh's", got)
	}
	wantShown := []string{
		"==> Install the Command Line Tools",
		"Install the Command Line Tools from the dialog on this Mac's screen. Setup carries on once they're installed.\n" +
			"If the dialog was closed, open it again with: xcode-select --install",
		"==> Log in to GitHub",
		"==> Check mise's version",
		"    mise 2026.12.4 is new enough",
		"==> Choose the desktop role",
		"==> Adopt the dotfiles",
		"==> Remove the bootstrap copy of atelier",
		"==> Wire Atelier.app's server",
		"    Tailscale Serve leaves :8443 to the server's own tailnet listener",
		"==> Check the services",
		"==> Record that setup is done",
	}
	if diff := cmp.Diff(wantShown, ui.shown); diff != "" {
		t.Errorf("shown (-want +got):\n%s", diff)
	}
	if got := f.read(t, filepath.Join(f.home, ".config", "mise", "miserc.local.toml")); !strings.Contains(got, "env = [\"desktop\"]\n") {
		t.Errorf("miserc.local.toml = %q", got)
	}
	// The app runs the server, so setup writes no LaunchAgent of its own.
	if _, err := os.Stat(filepath.Join(f.home, "Library", "LaunchAgents", "dev.atelier.server.plist")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("setup wrote a LaunchAgent beside Atelier.app: %v", err)
	}
}

func TestRunOnMacOSAgainSkipsWhatsDone(t *testing.T) {
	f := macFixture(t)
	f.done(t)
	f.cltInstalled(t)
	f.onTailnet(t)
	if err := os.Remove(filepath.Join(f.dir, "core-installed")); err != nil {
		t.Fatal(err)
	}
	f.touch(t, filepath.Join(f.home, ".config", "mise", "miserc.local.toml"), "env = [\"desktop\"]\n")
	ui := &fakeUI{}

	if err := Run(context.Background(), f.opts, ui); err != nil {
		t.Fatal(err)
	}

	wantShown := []string{
		"==> Install the Command Line Tools",
		"    the Command Line Tools are installed",
		"==> Log in to GitHub",
		"    gh is logged in to github.com",
		"==> Check mise's version",
		"    mise 2026.12.4 is new enough",
		"==> Choose the desktop role",
		"    ~/.config/mise/miserc.local.toml chooses it",
		"==> Adopt the dotfiles",
		"    the dotfiles are adopted; bootstrapping again",
		"==> Remove the bootstrap copy of atelier",
		"    only Atelier.app's atelier is installed",
		"==> Wire Atelier.app's server",
		"    Tailscale Serve leaves :8443 to the server's own tailnet listener",
		"==> Check the services",
		"==> Record that setup is done",
	}
	if diff := cmp.Diff(wantShown, ui.shown); diff != "" {
		t.Errorf("shown (-want +got):\n%s", diff)
	}
	for _, call := range f.log(t) {
		if strings.HasPrefix(call, "xcode-select --install") || strings.HasPrefix(call, "sudo") || strings.HasPrefix(call, "mise uninstall") || strings.HasPrefix(call, "tailscale serve --") || strings.HasPrefix(call, "mise self-update") {
			t.Errorf("setup ran %q with nothing to do", call)
		}
	}
}

// TestRunOnMacOSRemovesAnEarlierLaunchAgent removes the plist an earlier
// `atelier server install` wrote, which would keep the app's from loading.
func TestRunOnMacOSRemovesAnEarlierLaunchAgent(t *testing.T) {
	f := macFixture(t)
	f.done(t)
	f.cltInstalled(t)
	plist := filepath.Join(f.home, "Library", "LaunchAgents", "dev.atelier.server.plist")
	f.touch(t, plist, "<!-- Installed by `atelier server install`; `atelier server uninstall` removes it. -->\n")
	ui := &fakeUI{}

	if err := Run(context.Background(), f.opts, ui); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(plist); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the earlier plist is still there: %v", err)
	}
	if want := "Removed " + plist + ", which an earlier `atelier server install` wrote. Run `atelier mac restart`, so Atelier.app runs the server."; !slices.Contains(ui.shown, want) {
		t.Errorf("shown %q, want %q", ui.shown, want)
	}
}

// TestRunOnMacOSWithoutTheApp keeps the bootstrap copy, the only atelier
// there is, until the desktop module has installed Atelier.app.
func TestRunOnMacOSWithoutTheApp(t *testing.T) {
	f := macFixture(t)
	f.done(t)
	f.cltInstalled(t)
	if err := os.RemoveAll(f.svc.AppPath); err != nil {
		t.Fatal(err)
	}

	err := Run(context.Background(), f.opts, &fakeUI{})
	var step *StepError
	if !errors.As(err, &step) || step.Step != "Remove the bootstrap copy of atelier" || !strings.Contains(err.Error(), "brew-cask:") {
		t.Fatalf("Run() = %v, want the removal to stop without Atelier.app", err)
	}
	if !slices.Contains(f.log(t), "mise bootstrap --yes") || slices.Contains(f.log(t), "mise uninstall --all github:jeremytondo/atelier") {
		t.Errorf("calls = %q", f.log(t))
	}
}

// TestRunOnMacOSKeepsTheBootstrapCopy stops, keeping it, until brew-cask:
// links Atelier.app's atelier into /opt/homebrew/bin, so the Mac is never
// left without one.
func TestRunOnMacOSKeepsTheBootstrapCopy(t *testing.T) {
	f := macFixture(t)
	f.done(t)
	f.cltInstalled(t)
	if err := os.Remove(filepath.Join(homebrewBin, "atelier")); err != nil {
		t.Fatal(err)
	}

	err := Run(context.Background(), f.opts, &fakeUI{})
	var step *StepError
	if !errors.As(err, &step) || step.Step != "Remove the bootstrap copy of atelier" || !strings.Contains(err.Error(), "isn't Atelier.app's atelier") {
		t.Fatalf("Run() = %v, want the removal to stop", err)
	}
	if slices.Contains(f.log(t), "mise uninstall --all github:jeremytondo/atelier") {
		t.Errorf("setup removed the bootstrap copy: %q", f.log(t))
	}
}

// TestRunUpdatesMise updates a mise too old for the role's module before
// the role is written, on a Mac and on Linux, and stops when it can't.
func TestRunUpdatesMise(t *testing.T) {
	updated := func(t *testing.T, log []string) bool {
		t.Helper()
		i := slices.Index(log, "mise self-update --yes")
		if i > slices.Index(log, "mise bootstrap --yes") {
			t.Errorf("calls = %q, want mise updated before the bootstrap", log)
		}
		return i >= 0
	}

	// The desktop module needs 2026.12.4.
	f := macFixture(t)
	f.done(t)
	f.cltInstalled(t)
	f.touch(t, filepath.Join(f.dir, "mise-version"), "2026.11.16 macos-arm64 (2026-11-16)\n")
	if err := Run(context.Background(), f.opts, &fakeUI{}); err != nil {
		t.Fatal(err)
	}
	if !updated(t, f.log(t)) {
		t.Errorf("a desktop's mise 2026.11.16 wasn't updated")
	}

	// The workstation module needs only 2026.10.21.
	linux := newFixture(t)
	linux.done(t)
	linux.touch(t, filepath.Join(linux.dir, "mise-version"), "2026.11.16 linux-x64 (2026-11-16)\n")
	if err := Run(context.Background(), linux.opts, &fakeUI{}); err != nil {
		t.Fatal(err)
	}
	if updated(t, linux.log(t)) {
		t.Errorf("a workstation's mise 2026.11.16 was updated")
	}

	linux = newFixture(t)
	linux.done(t)
	linux.touch(t, filepath.Join(linux.dir, "mise-version"), "2026.10.4 linux-x64 (2026-10-04)\n")
	if err := Run(context.Background(), linux.opts, &fakeUI{}); err != nil {
		t.Fatal(err)
	}
	if !updated(t, linux.log(t)) {
		t.Errorf("a workstation's mise 2026.10.4 wasn't updated")
	}

	linux = newFixture(t)
	linux.done(t)
	linux.touch(t, filepath.Join(linux.dir, "mise-version"), "2026.10.4 linux-x64 (2026-10-04)\n")
	linux.touch(t, filepath.Join(linux.dir, "self-update-fails"), "")
	err := Run(context.Background(), linux.opts, &fakeUI{})
	var step *StepError
	if !errors.As(err, &step) || step.Step != "Check mise's version" || !strings.Contains(err.Error(), "older than 2026.10.21") {
		t.Fatalf("Run() = %v, want it to stop for mise", err)
	}
	if _, err := os.Stat(mise.ModulesFile(linux.home)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("setup wrote the role before mise was new enough: %v", err)
	}
}

func TestRunOnMacOSTurnsOffTheOldServe(t *testing.T) {
	f := macFixture(t)
	f.done(t)
	f.cltInstalled(t)
	f.onTailnet(t)
	f.serving(t, map[string]string{"8443": f.oldServe()})
	ui := &fakeUI{}

	if err := Run(context.Background(), f.opts, ui); err != nil {
		t.Fatal(err)
	}
	if log := f.log(t); !slices.Contains(log, "tailscale serve --https=8443 off") {
		t.Errorf("setup didn't turn off :8443; it ran:\n%s", strings.Join(log, "\n"))
	}
	if !slices.Contains(ui.shown, "Turned off Tailscale Serve's :8443, which pointed at serve.sock: the server listens on the tailnet itself now.") {
		t.Errorf("shown = %q", ui.shown)
	}
}

func TestRunOnMacOSStopsWhenTheInstallCantStart(t *testing.T) {
	for name, git := range map[string]bool{
		"no Command Line Tools": false,
		"a git that can't run":  true,
	} {
		t.Run(name, func(t *testing.T) {
			f := macFixture(t)
			f.touch(t, filepath.Join(f.dir, "gh-installed"), "")
			f.touch(t, filepath.Join(f.dir, "clt-install-fails"), "")
			if git {
				f.touch(t, filepath.Join(f.dir, "clt", "usr", "bin", "git"), "")
			}
			ui := &fakeUI{}

			err := Run(context.Background(), f.opts, ui)
			var stepErr *StepError
			if !errors.As(err, &stepErr) || stepErr.Step != "Install the Command Line Tools" {
				t.Fatalf("Run() = %v, want the Command Line Tools step to fail", err)
			}
			if !strings.Contains(err.Error(), "can't install the software") {
				t.Errorf("Run() = %v, want xcode-select's reason", err)
			}
			wantShown := []string{
				"==> Install the Command Line Tools",
				"Install the Command Line Tools with xcode-select --install, then run setup again.",
			}
			if diff := cmp.Diff(wantShown, ui.shown); diff != "" {
				t.Errorf("shown (-want +got):\n%s", diff)
			}
			wantLog := []string{
				"mise ls --installed --json gh",
				"mise exec gh@2.96.0 -- sh -c command -v \"$0\" gh",
				"xcode-select --print-path",
				"xcode-select --install",
				"xcode-select --print-path",
			}
			if diff := cmp.Diff(wantLog, f.log(t)); diff != "" {
				t.Errorf("calls (-want +got):\n%s", diff)
			}
		})
	}
}

func TestRunLeavesMiseTheTokenInTheEnvironment(t *testing.T) {
	f := macFixture(t)
	f.touch(t, filepath.Join(f.dir, "gh-installed"), "")
	f.touch(t, filepath.Join(f.dir, "logged-in"), "gho_secret\n")
	f.cltInstalled(t)
	t.Setenv("GITHUB_TOKEN", "ghp_environment")

	if err := Run(context.Background(), f.opts, &fakeUI{}); err != nil {
		t.Fatal(err)
	}
	if got := f.read(t, filepath.Join(f.dir, "mise-token")); got != "" {
		t.Errorf("mise was given the token %q, want it to use GITHUB_TOKEN", got)
	}
}

// TestCheckHealthWaitsForWhatSetupStarted checks the services only once a
// server setup just started answers, rather than reporting it down.
func TestCheckHealthWaitsForWhatSetupStarted(t *testing.T) {
	answers := 0
	var asked int
	ui := &fakeUI{}
	s := &setup{
		ui:   ui,
		role: Workstation,
		opts: Options{Health: func(context.Context, string) []string {
			asked = answers
			return []string{"ok  atelier service"}
		}},
		ready: []func(context.Context) bool{func(context.Context) bool {
			answers++
			return answers == 3
		}},
	}
	if err := s.checkHealth(context.Background()); err != nil {
		t.Fatal(err)
	}
	if asked != 3 {
		t.Errorf("Health ran after %d tries, want 3", asked)
	}
	if diff := cmp.Diff([]string{"ok  atelier service"}, ui.shown); diff != "" {
		t.Errorf("shown (-want +got):\n%s", diff)
	}
}

func TestMacCommandUpgrade(t *testing.T) {
	for _, kind := range []string{"clean", "no public link", "absolute", "relative", "file", "foreign", "indirect", "dangling"} {
		t.Run(kind, func(t *testing.T) {
			f := macFixture(t)
			f.done(t)
			f.cltInstalled(t)
			// Upgrades may have already removed install.sh's bootstrap copy.
			if err := os.Remove(filepath.Join(f.dir, "core-installed")); err != nil {
				t.Fatal(err)
			}
			old := filepath.Join(homebrewBin, "atelier-mac")
			helper := filepath.Join(f.svc.AppPath, "Contents", "Helpers", "atelier-mac")
			f.touch(t, helper, "signed helper")
			target := helper
			switch kind {
			case "no public link":
				if err := os.Remove(filepath.Join(homebrewBin, "atelier")); err != nil {
					t.Fatal(err)
				}
			case "clean", "file":
				target = ""
				if kind == "file" {
					f.touch(t, old, "unrelated")
					f.executable(t, old)
				}
			case "relative":
				var err error
				target, err = filepath.Rel(homebrewBin, helper)
				if err != nil {
					t.Fatal(err)
				}
			case "foreign":
				target = filepath.Join(f.dir, "Other.app", "Contents", "Helpers", "atelier-mac")
				f.touch(t, target, "unrelated")
			case "dangling":
				target = "unrelated"
			case "indirect":
				target = filepath.Join(f.dir, "mine")
				if err := os.Symlink(helper, target); err != nil {
					t.Fatal(err)
				}
			}
			if target != "" {
				if err := os.Symlink(target, old); err != nil {
					t.Fatal(err)
				}
			}
			if err := Run(t.Context(), f.opts, &fakeUI{}); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "absolute", "relative", "clean", "no public link":
				if _, err := os.Lstat(old); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("obsolete link remains: %v", err)
				}
			case "file":
				if data, err := os.ReadFile(old); err != nil || string(data) != "unrelated" {
					t.Errorf("unrelated executable: %q %v", data, err)
				}
			default:
				if got, err := os.Readlink(old); err != nil || got != target {
					t.Errorf("unrelated link: %q %v", got, err)
				}
			}
			if data, err := os.ReadFile(helper); err != nil || string(data) != "signed helper" {
				t.Errorf("private helper: %q %v", data, err)
			}
			if kind == "no public link" {
				if _, err := os.Lstat(filepath.Join(homebrewBin, "atelier")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("unexpected public link: %v", err)
				}
				return
			}
			if got, err := os.Readlink(filepath.Join(homebrewBin, "atelier")); err != nil || got != filepath.Join(filepath.Dir(helper), "atelier") {
				t.Errorf("public command: %q %v", got, err)
			}
		})
	}
}
