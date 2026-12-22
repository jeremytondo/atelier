// Package setup sets up a Linux machine or a Mac for its owner, a Mac as a
// desktop and a Linux machine as a workstation. It adopts the owner's
// dotfiles and configures services. See README.md for operator instructions.
//
// Each step is skipped when its result is already there, so a run that
// failed or was interrupted can simply run again, and running it again on a
// machine that's set up puts back anything that drifted. It restarts a
// server only when its service's definition changed.
package setup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/jeremytondo/atelier/internal/command"
	"github.com/jeremytondo/atelier/internal/integrations/gh"
	"github.com/jeremytondo/atelier/internal/integrations/github"
	"github.com/jeremytondo/atelier/internal/integrations/mise"
	"github.com/jeremytondo/atelier/internal/integrations/xcode"
	"github.com/jeremytondo/atelier/internal/service"
)

const (
	// DefaultDotfiles is the owner's dotfiles repository.
	DefaultDotfiles = "jeremytondo/dotfiles"
	// Desktop is a Mac, where Atelier.app runs the server and Rex.app
	// Rex's.
	Desktop = "desktop"
	// Workstation is a Linux machine, reached over SSH or through apps such
	// as T3 Code: every Atelier OS machine. It runs the Atelier server, Rex's
	// and T3 Code's as services.
	Workstation = "workstation"
	// CoreTool is the core, as mise installs it from this repository's
	// releases.
	CoreTool = "github:jeremytondo/atelier"
)

// Roles are the dotfiles module roles setup knows (config.<role>.toml).
// Distinct from host.Role (mac/vm/workstation): a Linux VM is set up as a
// workstation.
var Roles = []string{Desktop, Workstation}

// minMise is the oldest mise each role's module works with, its
// min_version: the desktop's brew-cask: tools need 2026.12.4, and the
// workstation's http:rex 2026.10.21.
var minMise = map[string]string{Desktop: "2026.12.4", Workstation: "2026.10.21"}

// ErrInProgress means another run of setup holds the lock.
var ErrInProgress = errors.New("setup is already in progress")

// StepError is a step that failed. The programs it ran have already shown
// their own output.
type StepError struct {
	Step string
	Err  error
}

func (e *StepError) Error() string { return e.Step + ": " + e.Err.Error() }
func (e *StepError) Unwrap() error { return e.Err }

// Options describe the machine, its user and what they asked for.
type Options struct {
	// Dotfiles is the repository to adopt, as OWNER/REPO or a URL;
	// DefaultDotfiles when it's empty. Naming another is for testing.
	Dotfiles string
	// TokenStdin means Token is the gh login to use, rather than a device
	// login.
	TokenStdin bool
	Token      string
	// Interactive means there's someone at a terminal to ask. Otherwise
	// nothing is asked, and sudo never prompts.
	Interactive bool
	// Tailnet means setup joins the machine to the tailnet: Atelier OS on
	// bare metal does. VMs and Macs join some other way, or not at all, and
	// setup wires Tailscale on any machine that's on it.
	Tailnet bool
	// Role is the machine's role: desktop on a Mac, and workstation on
	// Linux. When it's empty, setup takes the platform's.
	Role string
	// MacOS means the machine is a Mac. It needs Apple's Command Line Tools
	// for git, isn't reached over SSH, has no linger, already logs in to
	// zsh, and its Tailscale app takes no operator.
	MacOS bool

	// User is the owner's user name, who becomes Tailscale's operator.
	User string
	Home string
	// Shell is the login shell to set on Linux, /usr/bin/zsh.
	Shell string
	// LingerDir is where logind records linger, /var/lib/systemd/linger. A
	// Mac has none.
	LingerDir string
	// MisePath is mise, or "" when it isn't installed.
	MisePath string
	GitHub   github.DeviceFlow
	// InstallSkills provisions the local agent launchers before starting the server.
	InstallSkills func() error
	// Service describes the Atelier service, with its socket paths; setup
	// names the binary it runs.
	Service func() (service.Config, error)
	// Health checks the services setup wired, one line each, and is shown
	// last.
	Health func(ctx context.Context, role string) []string
	// Joined reports whether the machine is on the tailnet, and Operator
	// who Tailscale's operator is: tailscale.Joined and tailscale.Operator,
	// which tests replace.
	Joined   func(ctx context.Context) (bool, error)
	Operator func(ctx context.Context) (string, error)
	// Streams are shared with the programs setup runs.
	Streams command.Streams
}

// UI is how setup talks to the user.
type UI interface {
	// Step announces a step.
	Step(name string)
	// Already reports a step, or part of one, that's already done, or left
	// for later.
	Already(message string)
	// Say shows a message.
	Say(message string)
	// Ask shows a prompt and returns the answer. It fails when there's no one
	// to ask.
	Ask(prompt string) (string, error)
	// ShowCode shows a device code and where to enter it.
	ShowCode(code github.Code)
}

// StateDir is where setup keeps its state. The login hook in the Linux image
// reads setup-done from it.
func StateDir(home string) string {
	return filepath.Join(home, ".local", "state", "atelier")
}

// Follow the version selected by the user's global mise configuration.
// The latest link excludes prereleases even on a dev workstation.
func coreBinary(home string) string {
	return filepath.Join(home, ".local", "share", "mise", "installs", "github-jeremytondo-atelier", "global", "atelier")
}

// homebrewBin is where mise's brew-cask: links the commands a cask brings,
// such as Atelier.app's atelier.
var homebrewBin = "/opt/homebrew/bin"

// RecordedRole is the role ~/.config/mise/miserc.local.toml chooses, or ""
// when it chooses none.
func RecordedRole(home string) string {
	modules, _ := mise.Modules(home)
	for _, module := range modules {
		if slices.Contains(Roles, module) {
			return module
		}
	}
	return ""
}

// Run sets up the machine.
func Run(ctx context.Context, opts Options, ui UI) error {
	role, err := chooseRole(opts)
	if err != nil {
		return err
	}
	if opts.MisePath == "" {
		return errors.New("mise isn't installed; atelier-setup on Atelier OS, or install.sh on a Mac, installs it")
	}
	if opts.Dotfiles == "" {
		opts.Dotfiles = DefaultDotfiles
	}
	state := StateDir(opts.Home)
	streams := opts.Streams
	// mise reads the config where it runs, and stops at a project's
	// untrusted mise.toml.
	streams.Dir = opts.Home
	s := &setup{
		opts: opts,
		ui:   ui,
		mise: mise.Mise{Path: opts.MisePath, Streams: streams},
		role: role,
	}
	if err := os.MkdirAll(state, 0o755); err != nil {
		return err
	}
	unlock, err := lock(filepath.Join(state, "setup.lock"))
	if err != nil {
		return err
	}
	defer unlock()

	if err := s.findGH(ctx); err != nil {
		return &StepError{"Install gh", err}
	}
	type step struct {
		name string
		run  func(context.Context) error
	}

	// Before the dotfiles: the role, as soon as gh is logged in, so a run
	// that stops on the way still leaves the machine with its role; then
	// everything that needs root or the machine's identity.
	var steps []step
	if opts.MacOS {
		steps = append(steps, step{"Install the Command Line Tools", s.installCommandLineTools})
	}
	steps = append(steps,
		step{"Log in to GitHub", s.logIn},
		step{"Check mise's version", s.checkMise},
		step{"Choose the " + role + " role", s.writeRole},
	)
	// A Mac is where SSH sessions start, not where they arrive. Its
	// LaunchAgents run while its user is logged in, with no linger to turn
	// on, and zsh has been its login shell since macOS 10.15. Its Tailscale
	// app lets its user change Serve, with no operator.
	if !opts.MacOS {
		steps = append(steps, step{"Add SSH keys", s.addSSHKeys})
		if opts.Tailnet {
			steps = append(steps, step{"Join the tailnet", s.joinTailnet})
		}
		steps = append(steps,
			step{"Make " + opts.User + " Tailscale's operator", s.makeOperator},
			step{"Turn on linger", s.enableLinger},
			step{"Set the login shell to " + filepath.Base(opts.Shell), s.setShell},
		)
	}
	steps = append(steps, step{"Adopt the dotfiles", s.adopt})

	// A custom skill or an unwritable agent directory must not prevent
	// the machine from coming online.
	if opts.InstallSkills != nil {
		steps = append(steps, step{"Install the Atelier agent skills", func(context.Context) error {
			if err := opts.InstallSkills(); err != nil {
				ui.Say("Some skills were left alone. Check atelier skill status. " + err.Error())
			}
			return nil
		}})
	}

	// After them: wire what they installed.
	if role == Desktop {
		steps = append(steps,
			step{"Remove the bootstrap copy of atelier", s.removeBootstrapCore},
			step{"Wire Atelier.app's server", s.wireApp},
		)
	} else {
		steps = append(steps,
			step{"Install the Atelier server", s.installServer},
			step{"Run Rex's server", s.runRex},
		)
	}
	steps = append(steps,
		step{"Check the services", s.checkHealth},
		step{"Record that setup is done", func(context.Context) error {
			return os.WriteFile(filepath.Join(state, "setup-done"), nil, 0o644)
		}},
	)

	for _, step := range steps {
		ui.Step(step.name)
		if err := step.run(ctx); err != nil {
			return &StepError{step.name, err}
		}
	}
	return nil
}

// chooseRole is the platform's role: desktop on a Mac, and workstation on
// Linux. Options may name it, but not the other.
func chooseRole(opts Options) (string, error) {
	role := Workstation
	if opts.MacOS {
		role = Desktop
	}
	switch {
	case opts.Role == "" || opts.Role == role:
		return role, nil
	case !slices.Contains(Roles, opts.Role):
		return "", fmt.Errorf("there's no %q role; a Mac is a desktop, and a Linux machine a workstation", opts.Role)
	case opts.MacOS:
		return "", errors.New("a Mac is a desktop; a workstation is a Linux machine")
	}
	return "", errors.New("a desktop is a Mac; a Linux machine is a workstation")
}

type setup struct {
	opts Options
	ui   UI
	mise mise.Mise
	gh   gh.GH
	role string
	// tailnet is whether the machine is on the tailnet, once asked, and
	// tailnetErr why Tailscale couldn't be asked.
	tailnet    *bool
	tailnetErr error
	manager    *service.Manager
	// ready checks that a service setup restarted answers again.
	ready []func(context.Context) bool
}

// findGH finds the gh the bootstrap installed through mise, without the
// global config, which the dotfiles bring. Their `gh = "latest"` then finds
// this installation. When setup runs without the bootstrap, it installs gh
// here.
func (s *setup) findGH(ctx context.Context) error {
	version, err := s.mise.Installed(ctx, "gh")
	if err != nil {
		return err
	}
	if version == "" {
		s.ui.Step("Install gh")
		if err := s.mise.Install(ctx, "gh@latest"); err != nil {
			return err
		}
		if version, err = s.mise.Installed(ctx, "gh"); err != nil {
			return err
		}
	}
	path, err := s.mise.Which(ctx, "gh", version, "gh")
	if err != nil {
		return err
	}
	s.gh = gh.GH{Path: path, Dir: s.opts.Home}
	return nil
}

// logIn logs gh in to GitHub with github.Scopes. A login that's missing some
// of them, such as one from before setup asked for workflow, is made again,
// keeping the scopes it has. A login whose scopes can't be read is kept, and
// so is the old login when a new one doesn't finish: setup goes on with it.
func (s *setup) logIn(ctx context.Context) error {
	saved, err := s.gh.Grant(ctx, "")
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, gh.ErrLogin):
		return s.newLogin(ctx, gh.Grant{})
	case err != nil:
		s.ui.Say("Couldn't check the token's scopes; kept the login.")
		return nil
	case len(saved.Scopes) == 0:
		s.ui.Say("Couldn't read the token's scopes; kept the login.")
		return nil
	}
	missing := github.Missing(saved.Scopes)
	if len(missing) == 0 {
		s.ui.Already("gh is logged in to " + gh.Host)
		return nil
	}
	lacks := "gh's login lacks " + strings.Join(missing, ", ")
	switch {
	case s.opts.TokenStdin && s.opts.Token == "":
		s.ui.Say(lacks + ", and there's no token on standard input, so the login is kept. Add them with " + gh.RefreshCommand(missing...) + ".")
		return nil
	case s.opts.TokenStdin:
		s.ui.Say(lacks + ", so log in with the token.")
	case !s.opts.Interactive:
		s.ui.Say(lacks + ". Run setup at a terminal to log in again, or add them with " + gh.RefreshCommand(missing...) + ".")
		return nil
	default:
		s.ui.Say(lacks + ", so log in again.")
	}
	if err := s.newLogin(ctx, saved); err != nil {
		if ctx.Err() != nil {
			return err
		}
		s.ui.Say("The new login didn't finish, so the old one is kept: " + err.Error() + ". Add the missing scopes with " + gh.RefreshCommand(missing...) + ".")
	}
	return nil
}

// newLogin verifies replacements before gh saves them. A first login can
// still be useful with fewer scopes, so warn about missing grants afterward.
func (s *setup) newLogin(ctx context.Context, saved gh.Grant) error {
	token := s.opts.Token
	if !s.opts.TokenStdin {
		var err error
		token, err = s.deviceToken(ctx, github.Keeping(saved.Scopes))
		if err != nil {
			return err
		}
	}
	if token == "" {
		return errors.New("no token on standard input")
	}
	if saved.ID != 0 {
		next, err := s.gh.Grant(ctx, token)
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case err != nil || len(next.Scopes) == 0:
			return errors.New("couldn't verify the new token's account and scopes")
		case next.ID != saved.ID:
			return errors.New("the new token belongs to a different GitHub account")
		case len(github.Missing(next.Scopes, saved.Scopes...)) != 0:
			return errors.New("the new token doesn't cover all required and existing scopes")
		case github.AddsScopes(next.Scopes, saved.Scopes):
			return errors.New("the new token includes unrequested scopes")
		}
		return s.gh.LogIn(ctx, token)
	}
	if err := s.gh.LogIn(ctx, token); err != nil {
		return err
	}
	granted, _, err := s.gh.Scopes(ctx)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		s.ui.Say("Couldn't check the token's scopes. Run `atelier doctor` to check package access later.")
	case len(granted) == 0:
		s.ui.Say("Couldn't read the token's scopes.")
	default:
		if missing := github.Missing(granted); len(missing) > 0 {
			hint := "The token lacks " + strings.Join(missing, ", ") + ". Run " + gh.RefreshCommand(missing...)
			if s.opts.TokenStdin {
				hint += " where it came from, then hand it over again"
			}
			s.ui.Say(hint + ".")
		}
	}
	return nil
}

// deviceToken asks the owner to approve a token with scopes.
func (s *setup) deviceToken(ctx context.Context, scopes []string) (string, error) {
	for {
		code, err := s.opts.GitHub.Request(ctx, scopes)
		if err != nil {
			return "", err
		}
		s.ui.ShowCode(code)
		token, err := s.opts.GitHub.Wait(ctx, code)
		switch {
		case err == nil:
			return token, nil
		case !errors.Is(err, github.ErrExpired):
			return "", err
		}
		s.ui.Say("The code expired.")
		if !s.opts.Interactive {
			return "", err
		}
		if _, err := s.ui.Ask("Press Enter for a new code, or Ctrl-C to stop. "); err != nil {
			return "", err
		}
	}
}

// addSSHKeys lets the owner in over SSH with their GitHub account's keys,
// when the machine has none. One installed from the installer ISO starts with
// only a password, while VMs get keys from cloud-init.
func (s *setup) addSSHKeys(ctx context.Context) error {
	path := filepath.Join(s.opts.Home, ".ssh", "authorized_keys")
	if hasKeys(path) {
		s.ui.Already("~/.ssh/authorized_keys has keys")
		return nil
	}
	login, err := s.gh.User(ctx)
	if err != nil {
		return err
	}
	keys, err := s.gh.SSHKeys(ctx, login)
	if err != nil {
		return err
	}
	if len(keys) == 0 {
		s.ui.Say("GitHub has no SSH keys for " + login + ". Add one there, then run setup again to use it here.")
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.WriteString(strings.Join(keys, "\n") + "\n"); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	s.ui.Say("Added the SSH keys on " + login + "'s GitHub account.")
	return nil
}

// joinTailnet joins the machine to the tailnet, with its owner as
// Tailscale's operator. Tailscale shows its login address as a QR code, and
// someone approves it, so a run with no one to ask leaves it for later.
func (s *setup) joinTailnet(ctx context.Context) error {
	joined, err := s.opts.Joined(ctx)
	if err != nil {
		return err
	}
	if joined {
		s.ui.Already("this machine is on the tailnet")
		return nil
	}
	if !s.opts.Interactive {
		s.ui.Say("No one is here to approve it, so join later with `sudo tailscale up --qr`, then run setup again.")
		return nil
	}
	return s.asRoot(ctx, "tailscale", "up", "--qr", "--operator="+s.opts.User)
}

// onTailnet reports whether the machine is on the tailnet, asking Tailscale
// once. When Tailscale can't be asked, offTailnet says why.
func (s *setup) onTailnet(ctx context.Context) bool {
	if s.tailnet == nil {
		joined, err := s.opts.Joined(ctx)
		s.tailnet, s.tailnetErr = &joined, err
	}
	return *s.tailnet && s.tailnetErr == nil
}

// offTailnet says why Tailscale is left for a later run of setup.
func (s *setup) offTailnet() string {
	if s.tailnetErr != nil {
		return fmt.Sprintf("Tailscale didn't answer (%v)", s.tailnetErr)
	}
	return "this machine isn't on the tailnet"
}

// makeOperator makes the owner Tailscale's operator, so they change its
// settings without sudo, as `t3 pair --tailscale` does when it serves :443.
// It names the owner, never $USER, which sudo may have made root. A machine
// that joined the tailnet some other way, as a VM does, gets it too, once
// it's on the tailnet.
func (s *setup) makeOperator(ctx context.Context) error {
	if !s.onTailnet(ctx) {
		s.ui.Already(s.offTailnet() + ", so Tailscale is left for a later run of setup")
		return nil
	}
	if operator, err := s.opts.Operator(ctx); err == nil && operator == s.opts.User {
		s.ui.Already(s.opts.User + " is Tailscale's operator")
		return nil
	}
	return s.asRoot(ctx, "tailscale", "set", "--operator="+s.opts.User)
}

// checkMise makes sure mise is new enough for the role's module before it
// arrives: an older one stops at its min_version. The bootstrap installed
// mise in the home directory, on Linux and on a Mac, so it updates itself.
func (s *setup) checkMise(ctx context.Context) error {
	version, err := s.mise.Version(ctx)
	if err != nil {
		return err
	}
	want := minMise[s.role]
	if !mise.Older(version, want) {
		s.ui.Already("mise " + version + " is new enough")
		return nil
	}
	if err := s.mise.SelfUpdate(ctx); err != nil {
		return fmt.Errorf("mise %s is older than %s, which the %s module needs, and `mise self-update` failed (%v); update mise, then run setup again", version, want, s.role, err)
	}
	return nil
}

// enableLinger keeps the user's services running without a login session, so
// the dotfiles' history watcher keeps running.
func (s *setup) enableLinger(ctx context.Context) error {
	if _, err := os.Stat(filepath.Join(s.opts.LingerDir, s.opts.User)); err == nil {
		s.ui.Already("linger is on")
		return nil
	}
	return s.asRoot(ctx, "loginctl", "enable-linger", s.opts.User)
}

// installCommandLineTools installs Apple's Command Line Tools, which bring the
// git that adopting the dotfiles needs. macOS installs them from a dialog on
// the Mac's screen, so setup waits until they're there.
func (s *setup) installCommandLineTools(ctx context.Context) error {
	if xcode.Installed(ctx) {
		s.ui.Already("the Command Line Tools are installed")
		return nil
	}
	if err := xcode.Install(ctx); err != nil {
		// No dialog opened, so there is nothing to wait for. Running setup
		// again picks up an install that was already under way.
		if xcode.Installed(ctx) {
			return nil
		}
		s.ui.Say("Install the Command Line Tools with xcode-select --install, then run setup again.")
		return err
	}
	s.ui.Say("Install the Command Line Tools from the dialog on this Mac's screen. Setup carries on once they're installed.\n" +
		"If the dialog was closed, open it again with: xcode-select --install")
	for !xcode.Installed(ctx) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(commandLineToolsPoll):
		}
	}
	return nil
}

// commandLineToolsPoll is how often setup checks whether the Command Line
// Tools have finished installing.
var commandLineToolsPoll = 5 * time.Second

func (s *setup) setShell(ctx context.Context) error {
	shell, err := LoginShell(ctx, s.opts.User)
	if err != nil {
		return err
	}
	if shell == s.opts.Shell {
		s.ui.Already("the login shell is " + filepath.Base(s.opts.Shell))
		return nil
	}
	return s.asRoot(ctx, "usermod", "--shell", s.opts.Shell, s.opts.User)
}

// writeRole selects the dotfiles' module for the machine's role before they
// arrive, so the first bootstrap already applies it. Other modules the
// machine chose stay; another role is replaced, though what its module
// installed stays until `mise bootstrap unapply` removes it.
func (s *setup) writeRole(context.Context) error {
	modules, err := mise.Modules(s.opts.Home)
	if err != nil {
		return err
	}
	want := []string{s.role}
	for _, module := range modules {
		if !slices.Contains(Roles, module) {
			want = append(want, module)
		} else if module != s.role {
			s.ui.Say(fmt.Sprintf("This machine was a %s. What that role's module installed stays until `mise bootstrap unapply %s` removes it.", module, module))
		}
	}
	if slices.Equal(modules, want) {
		s.ui.Already("~/.config/mise/miserc.local.toml chooses it")
		return nil
	}
	return mise.SetModules(s.opts.Home, want...)
}

func (s *setup) adopt(ctx context.Context) error {
	token, err := s.gh.Token(ctx)
	if err != nil {
		return err
	}
	m := s.mise.WithGitHubToken(token)
	if mise.Adopted(s.opts.Home) {
		s.ui.Already("the dotfiles are adopted; bootstrapping again")
		return m.Bootstrap(ctx)
	}
	return m.Adopt(ctx, s.opts.Dotfiles)
}

// service returns this machine's Atelier service. On Linux, it changes
// Tailscale Serve as root, since some versions of tailscaled let only root
// point it at a socket.
func (s *setup) service() (*service.Manager, error) {
	if s.manager != nil {
		return s.manager, nil
	}
	cfg, err := s.opts.Service()
	if err != nil {
		return nil, err
	}
	cfg.Binary = coreBinary(s.opts.Home)
	if !s.opts.MacOS {
		cfg.SudoServe = s.asRoot
	}
	if s.manager, err = service.New(cfg); err != nil {
		return nil, err
	}
	return s.manager, nil
}

// removeBootstrapCore removes the atelier that install.sh installed with
// mise to run setup, once the desktop module has installed Atelier.app,
// which brings its own. Only the app's is then left on PATH, and it's always
// the same build as the app and the server it runs. It removes the copy only
// once brew-cask: has linked the app's atelier into /opt/homebrew/bin, so
// the Mac is never left without one. The setup running now keeps running
// from the removed copy.
func (s *setup) removeBootstrapCore(ctx context.Context) error {
	m, err := s.service()
	if err != nil {
		return err
	}
	if !m.AppRunsServer() {
		return fmt.Errorf("Atelier.app, which runs a desktop's server, isn't in %s; the dotfiles' desktop module installs it with mise's brew-cask:. Check `mise bootstrap packages status`, then run setup again", m.AppPath)
	}
	if err := removeOldMacLink(homebrewBin, m.AppPath); err != nil {
		return err
	}
	version, err := s.mise.Installed(ctx, CoreTool)
	if err != nil {
		return err
	}
	if version == "" {
		s.ui.Already("only Atelier.app's atelier is installed")
		return nil
	}
	link := filepath.Join(homebrewBin, "atelier")
	resolved, err := filepath.EvalSymlinks(link)
	app, appErr := filepath.EvalSymlinks(m.AppPath)
	if err != nil || appErr != nil || resolved != filepath.Join(app, "Contents", "Helpers", "atelier") {
		return fmt.Errorf("%s isn't Atelier.app's atelier, so setup keeps any bootstrap copy; the desktop module's brew-cask: links it there. Check `mise bootstrap packages status`, then run setup again", link)
	}
	return s.mise.Uninstall(ctx, CoreTool)
}

// The previous cask linked the signed update helper into this prefix.
// Only remove a direct link to that exact path, even on a repeat setup
// with no bootstrap core. Leave files, directories and indirect links alone.
func removeOldMacLink(bin, app string) error {
	link := filepath.Join(bin, "atelier-mac")
	target, err := os.Readlink(link)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.EINVAL) {
		return nil
	}
	if err != nil {
		return err
	}
	helper := filepath.Join(app, "Contents", "Helpers", "atelier-mac")
	rel, err := filepath.Rel(bin, helper)
	if target != helper && (err != nil || target != rel) {
		return nil
	}
	if err := os.Remove(link); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// wireApp readies the Mac for the server Atelier.app runs, as `atelier
// server install` does beside the app: it removes a LaunchAgent an earlier
// install wrote, which would keep the app's from loading, and frees :8443.
func (s *setup) wireApp(ctx context.Context) error {
	m, err := s.service()
	if err != nil {
		return err
	}
	result, err := m.Install(ctx, false)
	if err != nil {
		return err
	}
	if result.Removed != "" {
		s.ui.Say("Removed " + result.Removed + ", which an earlier `atelier server install` wrote. Run `atelier mac restart`, so Atelier.app runs the server.")
	}
	return s.freeServePort(ctx, m)
}

// installServer runs the workstation module's atelier as this machine's
// service, as `atelier server install` does, but restarts it only when the
// service changed. First, on the tailnet, it frees :8443 (see
// service.RemoveOldServe) so a restarted server binds its tailnet listener at
// once rather than waiting for the next poll.
func (s *setup) installServer(ctx context.Context) error {
	m, err := s.service()
	if err != nil {
		return err
	}
	if _, err := os.Stat(m.Binary); err != nil {
		return fmt.Errorf("the dotfiles' workstation module installs atelier (%s), but it isn't at %s; check `mise ls %s`, then run setup again", CoreTool, m.Binary, CoreTool)
	}
	if err := s.freeServePort(ctx, m); err != nil {
		return err
	}
	changed, err := m.Ensure(ctx)
	if err != nil {
		return err
	}
	if changed {
		s.ready = append(s.ready, func(ctx context.Context) bool {
			_, err := m.ServerStatus(ctx, m.Socket)
			return err == nil
		})
	} else {
		s.ui.Already(m.Unit() + " is installed")
	}
	return nil
}

// freeServePort turns off any legacy Serve :8443 rule on the tailnet (see
// service.RemoveOldServe) and reports the outcome.
func (s *setup) freeServePort(ctx context.Context, m *service.Manager) error {
	if !s.onTailnet(ctx) {
		s.ui.Already(s.offTailnet() + ", so Tailscale Serve's :" + service.ServePort + " is left for a later run of setup")
		return nil
	}
	removed, note, err := m.RemoveOldServe(ctx, "atelier setup")
	if err != nil {
		return err
	}
	switch {
	case removed:
		s.ui.Say("Turned off Tailscale Serve's :" + service.ServePort + ", which pointed at serve.sock: the server listens on the tailnet itself now.")
	case note != "":
		s.ui.Already(note)
	default:
		s.ui.Already("Tailscale Serve leaves :" + service.ServePort + " to the server's own tailnet listener")
	}
	return nil
}

// runRex runs Rex's server, which the workstation module installs, as
// rex.service, and points Tailscale Serve's :7297 at its socket, for the
// Rex apps on other machines. Rex is released on its own schedule, so a
// machine without it carries on without its server.
func (s *setup) runRex(ctx context.Context) error {
	m, err := s.service()
	if err != nil {
		return err
	}
	if _, err := os.Stat(service.RexBinary(s.opts.Home)); err != nil {
		s.ui.Say("Rex isn't installed at " + service.RexBinary(s.opts.Home) + ", so its server is left for a later run of setup; the workstation module installs it as http:rex.")
		return nil
	}
	changed, err := m.InstallRex(ctx)
	if err != nil {
		return err
	}
	if changed {
		s.ready = append(s.ready, func(context.Context) bool {
			_, err := os.Stat(m.RexServeSocket())
			return err == nil
		})
	} else {
		s.ui.Already(service.RexUnitName + " is installed")
	}
	if !s.onTailnet(ctx) {
		s.ui.Already(s.offTailnet() + ", so Tailscale Serve's :" + service.RexServePort + " is left for a later run of setup")
		return nil
	}
	changed, err = m.EnsureServe(ctx, service.RexServePort, m.RexServeSocket())
	if err == nil && !changed {
		s.ui.Already("Tailscale Serve's :" + service.RexServePort + " points at " + m.RexServeSocket())
	}
	return err
}

// serviceStartWait bounds how long the health check waits for a service
// setup restarted to answer.
var serviceStartWait = 3 * time.Second

// checkHealth shows how the services setup wired are doing, once the ones
// it restarted answer, or a few seconds on. Rex and T3 Code are released on
// their own schedules, so what it finds is reported, and never stops setup.
func (s *setup) checkHealth(ctx context.Context) error {
	deadline := time.Now().Add(serviceStartWait)
	for _, ready := range s.ready {
		for !ready(ctx) && time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	for _, line := range s.opts.Health(ctx, s.role) {
		s.ui.Say(line)
	}
	return nil
}

// asRoot runs a command with sudo, which may ask for a password when
// someone's there to type it.
func (s *setup) asRoot(ctx context.Context, args ...string) error {
	if !s.opts.Interactive {
		args = append([]string{"-n"}, args...)
	}
	return s.opts.Streams.Run(ctx, "sudo", args...)
}

// LoginShell returns a user's login shell from the passwd database.
func LoginShell(ctx context.Context, user string) (string, error) {
	entry, err := command.Output(ctx, "getent", "passwd", user)
	if err != nil {
		return "", err
	}
	fields := strings.Split(entry, ":")
	if len(fields) < 7 {
		return "", fmt.Errorf("getent passwd %s: unexpected entry %q", user, entry)
	}
	return fields[6], nil
}

// lock takes the setup lock, which is released when the process ends,
// including by exec. Programs setup runs don't inherit it, so a process they
// leave running never holds it.
func lock(path string) (func(), error) {
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, ErrInProgress
		}
		return nil, err
	}
	return func() { file.Close() }, nil
}

// hasKeys reports whether an authorized_keys file lists a key.
func hasKeys(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			return true
		}
	}
	return false
}
