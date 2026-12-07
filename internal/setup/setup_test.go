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
	"github.com/jeremytondo/atelier/internal/service"
)

// The fakes log each call to $FAKE_DIR/log, and keep their state as files in
// $FAKE_DIR: gh-installed, core-installed (setup's bootstrap copy of atelier),
// logged-in (holding the token), gh-keys (the account's SSH keys), zsh,
// tailnet, operator (Tailscale's), serve.json (Tailscale Serve's config),
// serve-fails-PORT (Serve refuses to map PORT), mise-token (the GitHub token
// mise was given), and on a Mac, clt (the
// Command Line Tools' developer directory) and clt-requested. Adopting the
// dotfiles installs the workstation module's atelier and Rex, unless
// no-role-tools is there.
const (
	fakeMise = `#!/bin/sh
echo "mise $*" >>"$FAKE_DIR/log"
case $1 in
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
		mkdir -p "$installs/github-jeremytondo-atelier/latest" "$installs/http-rex/latest"
		: >"$installs/github-jeremytondo-atelier/latest/atelier"
		: >"$installs/http-rex/latest/rex"
	fi
	;;
esac
`
	fakeGH = `#!/bin/sh
echo "gh $*" >>"$FAKE_DIR/log"
case "$1 $2" in
"auth status") [ -e "$FAKE_DIR/logged-in" ] ;;
"auth login") cat >"$FAKE_DIR/logged-in" ;;
"auth token") cat "$FAKE_DIR/logged-in" ;;
"repo view")
	case $3 in
	*/missing) echo "GraphQL: Could not resolve to a Repository" >&2; exit 1 ;;
	https://github.com/*) echo "${3#https://github.com/}" ;;
	*) echo "$3" ;;
	esac
	;;
"api user") echo octo ;;
"api users/octo/keys") [ ! -e "$FAKE_DIR/gh-keys" ] || cat "$FAKE_DIR/gh-keys" ;;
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
	for _, name := range []string{"MISE_GITHUB_TOKEN", "GITHUB_API_TOKEN", "GITHUB_TOKEN"} {
		t.Setenv(name, "")
	}
	f := &fixture{dir: dir, home: home}
	f.svc = service.Config{
		Platform:    service.Linux,
		Home:        home,
		UID:         1000,
		Socket:      filepath.Join(dir, "run", "server.sock"),
		ServeSocket: filepath.Join(dir, "run", "serve.sock"),
		Runner:      binRunner{bin},
		Ping:        func(context.Context, string) error { return nil },
	}
	f.opts = Options{
		User:      "tester",
		Home:      home,
		Shell:     "/usr/bin/zsh",
		LingerDir: filepath.Join(dir, "linger"),
		MisePath:  filepath.Join(bin, "mise"),
		Service:   func() (service.Config, error) { return f.svc, nil },
		Streams:   command.Streams{Stdout: os.Stderr, Stderr: os.Stderr},
	}
	return f
}

// onTailnet puts the machine on the tailnet, with the owner as Tailscale's
// operator.
func (f *fixture) onTailnet(t *testing.T) {
	t.Helper()
	f.touch(t, filepath.Join(f.dir, "tailnet"), "")
	f.touch(t, filepath.Join(f.dir, "operator"), "tester")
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
	"gh auth status --hostname github.com",
}

func TestRunWithToken(t *testing.T) {
	f := newFixture(t)
	f.opts.TokenStdin = true
	f.opts.Token = "gho_secret"
	f.opts.Dotfiles = "https://github.com/octo/dotfiles"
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
		"gh auth status --hostname github.com",
		"gh auth login --hostname github.com --with-token",
		"gh api user --jq .login",
		"gh api users/octo/keys --jq .[].key",
		"tailscale status --json",
		"gh repo view https://github.com/octo/dotfiles --json nameWithOwner --jq .nameWithOwner",
		"sudo -n loginctl enable-linger tester",
		"getent passwd tester",
		"sudo -n usermod --shell /usr/bin/zsh tester",
		"gh auth token --hostname github.com",
		"mise bootstrap --adopt octo/dotfiles --take-remote-all --yes",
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
		"==> Choose the workstation role",
		"==> Add SSH keys",
		"Added the SSH keys on octo's GitHub account.",
		"==> Make tester Tailscale's operator",
		"    this machine isn't on the tailnet; once it is, run setup again to wire Tailscale",
		"==> Check the dotfiles",
		"==> Turn on linger",
		"==> Set the login shell to zsh",
		"==> Adopt the dotfiles",
		"==> Install the Atelier server",
		"This machine isn't on the tailnet, so Tailscale Serve's :8443 is left for a later run of setup.",
		"==> Run Rex's server",
		"This machine isn't on the tailnet, so Tailscale Serve's :7297 is left for a later run of setup.",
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
	// The service runs the workstation module's atelier, through mise's
	// latest link, which follows upgrades.
	unit := f.read(t, filepath.Join(f.home, ".config", "systemd", "user", "atelier.service"))
	if want := "ExecStart=" + CoreBinary(f.home) + " server run"; !strings.Contains(unit, want) {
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
		"gh repo view jeremytondo/dotfiles --json nameWithOwner --jq .nameWithOwner",
		"sudo loginctl enable-linger tester",
		"getent passwd tester",
		"sudo usermod --shell /usr/bin/zsh tester",
		"gh auth token --hostname github.com",
		"mise bootstrap --adopt jeremytondo/dotfiles --take-remote-all --yes",
		"systemctl --user daemon-reload",
		"systemctl --user enable atelier.service",
		"systemctl --user restart atelier.service",
		"tailscale serve status --json",
		"sudo tailscale serve --bg --yes --https=8443 unix:"+f.svc.ServeSocket,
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
		"==> Choose the workstation role",
		"==> Add SSH keys",
		"    ~/.ssh/authorized_keys has keys",
		"==> Join the tailnet",
		"==> Make tester Tailscale's operator",
		"    tester is Tailscale's operator",
		"==> Check the dotfiles",
		"==> Turn on linger",
		"==> Set the login shell to zsh",
		"==> Adopt the dotfiles",
		"==> Install the Atelier server",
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
	f.serving(t, map[string]string{"8443": f.svc.ServeSocket, "7297": "/run/user/1000/rex-serve.sock"})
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
		// A restart would cut short what the server is doing.
		"systemctl --user show --timestamp=utc atelier.service --property=LoadState,ActiveState,SubState,UnitFileState,MainPID,ActiveEnterTimestamp",
		"tailscale serve status --json",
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
		"==> Choose the workstation role",
		"    ~/.config/mise/miserc.local.toml chooses it",
		"==> Add SSH keys",
		"    ~/.ssh/authorized_keys has keys",
		"==> Make tester Tailscale's operator",
		"    tester is Tailscale's operator",
		"==> Check the dotfiles",
		"    the dotfiles are adopted",
		"==> Turn on linger",
		"    linger is on",
		"==> Set the login shell to zsh",
		"    the login shell is zsh",
		"==> Adopt the dotfiles",
		"    the dotfiles are adopted; bootstrapping again",
		"==> Install the Atelier server",
		"    atelier.service is installed and running",
		"    Tailscale Serve's :8443 points at " + f.svc.ServeSocket,
		"==> Run Rex's server",
		"    rex.service is installed",
		"    Tailscale Serve's :7297 points at /run/user/1000/rex-serve.sock",
		"==> Record that setup is done",
	}
	if diff := cmp.Diff(wantShown, ui.shown); diff != "" {
		t.Errorf("shown (-want +got):\n%s", diff)
	}
}

// TestRunPutsBackWhatDrifted runs setup again on a machine that joined the
// tailnet some other way, as a VM does, or lost its operator or Serve
// mappings: setup sets them.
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
		"sudo tailscale set --operator=tester",
		"sudo tailscale serve --bg --yes --https=8443 unix:" + f.svc.ServeSocket,
		"sudo tailscale serve --bg --yes --https=7297 unix:/run/user/1000/rex-serve.sock",
	} {
		if !slices.Contains(log, want) {
			t.Errorf("setup didn't run %q; it ran:\n%s", want, strings.Join(log, "\n"))
		}
	}
	if got := f.read(t, filepath.Join(f.dir, "operator")); got != "tester" {
		t.Errorf("Tailscale's operator = %q", got)
	}
}

// TestRunLeavesOthersServeMappings never takes a port Tailscale Serve
// proxies somewhere else.
func TestRunLeavesOthersServeMappings(t *testing.T) {
	f := newFixture(t)
	f.done(t)
	f.onTailnet(t)
	f.serving(t, map[string]string{"8443": "/elsewhere.sock"})

	err := Run(context.Background(), f.opts, &fakeUI{})
	var step *StepError
	if !errors.As(err, &step) || step.Step != "Install the Atelier server" || !strings.Contains(err.Error(), "points at unix:/elsewhere.sock") {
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
	f.touch(t, CoreBinary(f.home), "")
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
	if !errors.As(err, &step) || step.Step != "Install the Atelier server" || !strings.Contains(err.Error(), CoreBinary(f.home)) {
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
		{name: "a Mac", macOS: true, want: "env = [\"desktop\"]\n"},
		{name: "a headless Mac", macOS: true, role: Workstation, want: "env = [\"workstation\"]\n"},
		{name: "a headless Mac again", macOS: true, recorded: "env = [\"workstation\"]\n", want: "env = [\"workstation\"]\n"},
		{
			name: "another role", macOS: true, role: Workstation, recorded: "env = [\"desktop\", \"work\"]\n",
			want:     "env = [\"workstation\", \"work\"]\n",
			wantSaid: "This machine was a desktop. What that role set up stays until `mise bootstrap unapply desktop` removes it.",
		},
		{name: "other modules", recorded: "env = [\"work\"]\n", want: "env = [\"workstation\", \"work\"]\n"},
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
	for role, want := range map[string]string{
		Desktop: "a desktop is a Mac",
		"lab":   `there's no "lab" role`,
	} {
		f := newFixture(t)
		f.opts.Role = role
		err := Run(context.Background(), f.opts, &fakeUI{})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Run() as %s = %v, want %q", role, err, want)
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

func TestRunStopsOnMissingRepository(t *testing.T) {
	f := newFixture(t)
	f.touch(t, filepath.Join(f.dir, "logged-in"), "")
	f.touch(t, filepath.Join(f.home, ".ssh", "authorized_keys"), "ssh-ed25519 AAAA octo\n")
	f.opts.Dotfiles = "octo/missing"

	err := Run(context.Background(), f.opts, &fakeUI{})
	var step *StepError
	if !errors.As(err, &step) || step.Step != "Check the dotfiles" || !strings.Contains(err.Error(), "Could not resolve") {
		t.Fatalf("Run() = %v, want a failed check naming gh's error", err)
	}
	for _, call := range f.log(t) {
		if strings.HasPrefix(call, "sudo") || strings.HasPrefix(call, "mise bootstrap") {
			t.Errorf("setup ran %q after the check failed", call)
		}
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
			if diff := cmp.Diff(tt.wantCalls, log[3:3+len(tt.wantCalls)]); diff != "" {
				t.Errorf("calls (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tt.wantShown, ui.shown[5:5+len(tt.wantShown)]); diff != "" {
				t.Errorf("shown (-want +got):\n%s", diff)
			}
			if next := ui.shown[5+len(tt.wantShown)]; next != "==> Make tester Tailscale's operator" {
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
	if diff := cmp.Diff(want, ui.shown[3:5]); diff != "" {
		t.Errorf("shown (-want +got):\n%s", diff)
	}
	if _, err := os.Stat(filepath.Join(f.home, ".ssh", "authorized_keys")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("setup wrote authorized_keys with no keys: %v", err)
	}
}

// macFixture is a Mac's fixture, with no SSH keys to add, and no linger or
// login shell to set. Atelier.app is installed, as the desktop module
// installs it, with its atelier linked into Homebrew's bin, which is on
// PATH, and so is install.sh's bootstrap copy of atelier. PATH holds none of
// the machine's own atelier.
func macFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.opts.MacOS = true
	f.opts.Shell = ""
	f.opts.LingerDir = ""
	f.svc.Platform = service.MacOS
	f.svc.Socket = filepath.Join(f.home, "Library", "Application Support", "Atelier", "server.sock")
	f.svc.ServeSocket = filepath.Join(f.home, "Library", "Application Support", "Atelier", "serve.sock")
	f.svc.AppPath = filepath.Join(f.dir, "Atelier.app")
	f.touch(t, filepath.Join(f.svc.AppPath, service.AppAgentPath), "<plist/>")
	helper := filepath.Join(f.svc.AppPath, "Contents", "Helpers", "atelier")
	f.touch(t, helper, "")
	f.executable(t, helper)
	brew := filepath.Join(f.dir, "homebrew", "bin")
	if err := os.MkdirAll(brew, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(helper, filepath.Join(brew, "atelier")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", strings.Join([]string{filepath.Join(f.dir, "bin"), brew, "/usr/bin", "/bin"}, ":"))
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
// and Tailscale Serve points at the server the app runs.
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
		"gh auth status --hostname github.com",
		"gh auth login --hostname github.com --with-token",
		"tailscale status --json",
		"tailscale debug prefs",
		"sudo -n tailscale set --operator=tester",
		"gh repo view jeremytondo/dotfiles --json nameWithOwner --jq .nameWithOwner",
		"gh auth token --hostname github.com",
		"mise bootstrap --adopt jeremytondo/dotfiles --take-remote-all --yes",
		"mise ls --installed --json github:jeremytondo/atelier",
		"mise uninstall --all github:jeremytondo/atelier",
		"tailscale serve status --json",
		// As the user, whom the Tailscale app lets change Serve.
		"tailscale serve --bg --yes --https=8443 unix:" + f.svc.ServeSocket,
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
		"==> Choose the desktop role",
		"==> Make tester Tailscale's operator",
		"==> Check the dotfiles",
		"==> Adopt the dotfiles",
		"==> Remove the bootstrap copy of atelier",
		"==> Put Atelier.app's server on the tailnet",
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
	f.serving(t, map[string]string{"8443": f.svc.ServeSocket})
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
		"==> Choose the desktop role",
		"    ~/.config/mise/miserc.local.toml chooses it",
		"==> Make tester Tailscale's operator",
		"    tester is Tailscale's operator",
		"==> Check the dotfiles",
		"    the dotfiles are adopted",
		"==> Adopt the dotfiles",
		"    the dotfiles are adopted; bootstrapping again",
		"==> Remove the bootstrap copy of atelier",
		"    only Atelier.app's atelier is installed",
		"==> Put Atelier.app's server on the tailnet",
		"    Tailscale Serve's :8443 points at " + f.svc.ServeSocket,
		"==> Record that setup is done",
	}
	if diff := cmp.Diff(wantShown, ui.shown); diff != "" {
		t.Errorf("shown (-want +got):\n%s", diff)
	}
	for _, call := range f.log(t) {
		if strings.HasPrefix(call, "xcode-select --install") || strings.HasPrefix(call, "sudo") || strings.HasPrefix(call, "mise uninstall") || strings.HasPrefix(call, "tailscale serve --bg") {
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
	if want := "Removed " + plist + ", which an earlier `atelier server install` wrote. Run `atelier-mac restart`, so Atelier.app runs the server."; !slices.Contains(ui.shown, want) {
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

// TestRunOnMacOSKeepsTheBootstrapCopy keeps it, and says why, when the
// atelier on PATH outside mise isn't Atelier.app's, so the Mac is never
// left without one.
func TestRunOnMacOSKeepsTheBootstrapCopy(t *testing.T) {
	for name, tt := range map[string]struct {
		link string
		want string
	}{
		"no link":         {want: "No atelier outside mise is on PATH, so the bootstrap copy stays"},
		"another atelier": {link: "other", want: "not Atelier.app's, so the bootstrap copy stays"},
	} {
		t.Run(name, func(t *testing.T) {
			f := macFixture(t)
			f.done(t)
			f.cltInstalled(t)
			link := filepath.Join(f.dir, "homebrew", "bin", "atelier")
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
			if tt.link != "" {
				other := filepath.Join(f.dir, tt.link, "atelier")
				f.touch(t, other, "")
				f.executable(t, other)
				if err := os.Symlink(other, link); err != nil {
					t.Fatal(err)
				}
			}
			ui := &fakeUI{}

			if err := Run(context.Background(), f.opts, ui); err != nil {
				t.Fatal(err)
			}
			i := slices.Index(ui.shown, "==> Remove the bootstrap copy of atelier")
			if i < 0 || !strings.Contains(ui.shown[i+1], tt.want) || !strings.Contains(ui.shown[i+1], "atelier doctor") {
				t.Errorf("shown = %q, want %q", ui.shown, tt.want)
			}
			if slices.Contains(f.log(t), "mise uninstall --all github:jeremytondo/atelier") {
				t.Errorf("setup removed the bootstrap copy: %q", f.log(t))
			}
		})
	}
}

// TestRunOnMacOSWhenTailscaleTakesNoOperator carries on: the Tailscale app
// lets its user change Serve.
func TestRunOnMacOSWhenTailscaleTakesNoOperator(t *testing.T) {
	f := macFixture(t)
	f.done(t)
	f.cltInstalled(t)
	f.touch(t, filepath.Join(f.dir, "tailnet"), "")
	f.touch(t, filepath.Join(f.dir, "sudo-fails"), "")
	ui := &fakeUI{}

	if err := Run(context.Background(), f.opts, ui); err != nil {
		t.Fatal(err)
	}
	i := slices.Index(ui.shown, "==> Make tester Tailscale's operator")
	if i < 0 || !strings.HasPrefix(ui.shown[i+1], "Tailscale didn't take an operator (") {
		t.Errorf("shown = %q", ui.shown)
	}
}

// headlessMac is a Mac set up before as a workstation, without Atelier.app.
func headlessMac(t *testing.T) *fixture {
	t.Helper()
	f := macFixture(t)
	f.done(t)
	f.cltInstalled(t)
	f.onTailnet(t)
	if err := os.RemoveAll(f.svc.AppPath); err != nil {
		t.Fatal(err)
	}
	f.opts.Role = Workstation
	return f
}

// TestRunOnAHeadlessMac runs the workstation module's atelier and Rex from
// launchd, each with its Serve mapping.
func TestRunOnAHeadlessMac(t *testing.T) {
	f := headlessMac(t)
	ui := &fakeUI{}

	if err := Run(context.Background(), f.opts, ui); err != nil {
		t.Fatal(err)
	}

	plist := filepath.Join(f.home, "Library", "LaunchAgents", "dev.atelier.server.plist")
	rexPlist := filepath.Join(f.home, "Library", "LaunchAgents", "dev.atelier.rex.plist")
	rexSocket := filepath.Join(f.home, ".local", "state", "atelier", "rex-serve.sock")
	wantTail := []string{
		"mise bootstrap --yes",
		"launchctl print gui/1000/dev.atelier.server",
		"launchctl enable gui/1000/dev.atelier.server",
		"launchctl bootstrap gui/1000 " + plist,
		"tailscale serve status --json",
		"tailscale serve --bg --yes --https=8443 unix:" + f.svc.ServeSocket,
		"launchctl print gui/1000/dev.atelier.rex",
		"launchctl enable gui/1000/dev.atelier.rex",
		"launchctl bootstrap gui/1000 " + rexPlist,
		"tailscale serve status --json",
		"tailscale serve --bg --yes --https=7297 unix:" + rexSocket,
	}
	log := f.log(t)
	if diff := cmp.Diff(wantTail, log[len(log)-len(wantTail):]); diff != "" {
		t.Errorf("calls (-want +got):\n%s", diff)
	}
	if got := f.read(t, plist); !strings.Contains(got, "<string>"+CoreBinary(f.home)+"</string>") {
		t.Errorf("the plist doesn't run the workstation module's atelier:\n%s", got)
	}
	if got := f.read(t, rexPlist); !strings.Contains(got, "<string>"+service.RexBinary(f.home)+"</string>") || !strings.Contains(got, "<string>tailnet-serve://"+rexSocket+"</string>") {
		t.Errorf("Rex's plist doesn't run mise's Rex on its Serve socket:\n%s", got)
	}
	if slices.Contains(ui.shown, "==> Remove the bootstrap copy of atelier") || !slices.Contains(ui.shown, "==> Run Rex's server") {
		t.Errorf("shown = %q", ui.shown)
	}
	if got := f.read(t, filepath.Join(f.home, ".config", "mise", "miserc.local.toml")); !strings.Contains(got, "env = [\"workstation\"]\n") {
		t.Errorf("miserc.local.toml = %q", got)
	}
}

// TestRunOnAHeadlessMacAgain restarts neither server, and leaves Serve's
// mappings as they are.
func TestRunOnAHeadlessMacAgain(t *testing.T) {
	f := headlessMac(t)
	if err := Run(context.Background(), f.opts, &fakeUI{}); err != nil {
		t.Fatal(err)
	}
	rexSocket := filepath.Join(f.home, ".local", "state", "atelier", "rex-serve.sock")
	f.serving(t, map[string]string{"8443": f.svc.ServeSocket, "7297": rexSocket})
	if err := os.Remove(filepath.Join(f.dir, "log")); err != nil {
		t.Fatal(err)
	}
	ui := &fakeUI{}

	if err := Run(context.Background(), f.opts, ui); err != nil {
		t.Fatal(err)
	}

	wantTail := []string{
		"mise bootstrap --yes",
		"launchctl print gui/1000/dev.atelier.server",
		"tailscale serve status --json",
		// kickstart without -k leaves a running Rex alone.
		"launchctl print gui/1000/dev.atelier.rex",
		"launchctl kickstart gui/1000/dev.atelier.rex",
		"tailscale serve status --json",
	}
	log := f.log(t)
	if diff := cmp.Diff(wantTail, log[len(log)-len(wantTail):]); diff != "" {
		t.Errorf("calls (-want +got):\n%s", diff)
	}
	want := []string{
		"==> Install the Atelier server",
		"    dev.atelier.server is installed and running",
		"    Tailscale Serve's :8443 points at " + f.svc.ServeSocket,
		"==> Run Rex's server",
		"    dev.atelier.rex is installed",
		"    Tailscale Serve's :7297 points at " + rexSocket,
	}
	if i := slices.Index(ui.shown, want[0]); i < 0 || !slices.Equal(ui.shown[i:i+len(want)], want) {
		t.Errorf("shown = %q, want %q", ui.shown, want)
	}
}

// TestRunOnAHeadlessMacWhenServeRefusesRex carries on: a sandboxed Tailscale
// app may not reach Rex's socket, which is reported, as doctor reports it.
func TestRunOnAHeadlessMacWhenServeRefusesRex(t *testing.T) {
	f := headlessMac(t)
	f.touch(t, filepath.Join(f.dir, "serve-fails-7297"), "")
	ui := &fakeUI{}

	if err := Run(context.Background(), f.opts, ui); err != nil {
		t.Fatal(err)
	}
	i := slices.Index(ui.shown, "==> Run Rex's server")
	if i < 0 || !strings.HasPrefix(ui.shown[i+1], "Tailscale Serve's :7297 isn't pointed at Rex's socket") || !strings.Contains(ui.shown[i+1], "atelier doctor") {
		t.Errorf("shown = %q", ui.shown)
	}
	if _, err := os.Stat(filepath.Join(StateDir(f.home), "setup-done")); err != nil {
		t.Errorf("setup didn't record that it's done: %v", err)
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
