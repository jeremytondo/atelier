// Package setup sets up a Linux machine or a Mac for its owner, as one of two
// roles, and wires the whole stack, so nothing is left to do by hand. It
// needs a GitHub login from the owner; everything else comes from the
// owner's dotfiles, jeremytondo/dotfiles, a mise setup repository, and from
// this package.
//
// The two halves own different things. The dotfiles own what runs in the
// user's space: the tools, the apps a desktop Mac installs with mise's
// brew-cask:, and the configs. Setup owns what needs root, the machine's
// identity, or a socket and a port kept in step: Tailscale and its operator,
// linger, SSH keys, the Command Line Tools, the machine's role, the Atelier
// service, and on a workstation, Rex's service, and their Tailscale Serve
// mappings.
//
// It runs in three phases. Before the dotfiles arrive, it writes the
// machine's role, right after logging in to GitHub, so the first bootstrap
// applies the role's module, and readies the machine. Then it adopts the
// dotfiles. Then it wires what they installed:
//
//   - desktop, a Mac used at its screen: Atelier.app, which the desktop
//     module installs, runs the server, so setup removes its own bootstrap
//     copy of atelier, so only the app's is on PATH, and points Tailscale
//     Serve's :8443 at the app's server.
//   - workstation, a headless Linux machine or Mac: setup runs the
//     workstation module's atelier as a service, with Serve's :8443, and
//     Rex's server as a service too, rex.service or the dev.atelier.rex
//     LaunchAgent, with Serve's :7297.
//
// Setup only restarts a service whose definition it changed, or that isn't
// running, so running it again doesn't cut short what the servers are
// doing.
//
// The atelier-setup bootstrap in the Linux image installs mise, gh and the
// core, then hands off to this. On a Mac, the core's install.sh does the
// same. Each step is skipped when its result is already there, so a run that
// failed or was interrupted can simply run again, and running it again on a
// machine that's set up puts back anything that drifted.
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
	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/integrations/xcode"
	"github.com/jeremytondo/atelier/internal/service"
)

const (
	// DefaultDotfiles is the owner's dotfiles repository.
	DefaultDotfiles = "jeremytondo/dotfiles"
	// Desktop is a Mac used at its screen, where Atelier.app runs the
	// server.
	Desktop = "desktop"
	// Workstation is a headless machine, reached over SSH or through apps
	// such as T3 Code: every Atelier OS machine, and a headless Mac.
	Workstation = "workstation"
	// CoreTool is the core, as mise installs it from this repository's
	// releases.
	CoreTool = "github:jeremytondo/atelier"
)

// Roles are the roles setup knows, each a module of the dotfiles,
// config.<role>.toml.
var Roles = []string{Desktop, Workstation}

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
	// login. Nothing is asked then, and sudo never prompts.
	TokenStdin bool
	Token      string
	// Interactive means there's someone at a terminal to ask.
	Interactive bool
	// Tailnet means setup joins the machine to the tailnet: Atelier OS on
	// bare metal does. VMs and Macs join some other way, or not at all, and
	// setup wires Tailscale on any machine that's on it.
	Tailnet bool
	// Role is the machine's role, desktop or workstation. When it's empty,
	// setup keeps the role chosen earlier, or takes the platform's: desktop
	// on a Mac, and workstation on Linux, which is always headless.
	Role string
	// MacOS means the machine is a Mac. It needs Apple's Command Line Tools
	// for git, isn't reached over SSH, has no linger, and already logs in to
	// zsh.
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
	// Service describes the Atelier service, with its socket paths; setup
	// names the binary it runs. It's asked only once the dotfiles are
	// adopted.
	Service func() (service.Config, error)
	// Health checks the services setup wired, one line each, and is shown
	// last. Nil skips it.
	Health func(ctx context.Context, role string) []string
	// Streams are shared with the programs setup runs.
	Streams command.Streams
}

// UI is how setup talks to the user.
type UI interface {
	// Step announces a step.
	Step(name string)
	// Already reports a step, or part of one, that's already done.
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

// CoreBinary is the core the workstation module installs, through its mise
// latest link, which follows `mise upgrade`, so the service keeps running the
// newest one.
func CoreBinary(home string) string {
	return filepath.Join(home, ".local", "share", "mise", "installs", "github-jeremytondo-atelier", "latest", "atelier")
}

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
	s := &setup{
		opts: opts,
		ui:   ui,
		mise: mise.Mise{Path: opts.MisePath, Streams: opts.Streams},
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

	// Before the dotfiles: everything that needs root or the machine's
	// identity, and the role, so the first bootstrap applies its module.
	var steps []step
	if opts.MacOS {
		steps = append(steps, step{"Install the Command Line Tools", s.installCommandLineTools})
	}
	// The role is written right after the login, before Tailscale and the
	// rest, so a run that stops on the way still leaves the machine with
	// its role, and a bootstrap by hand applies the role's module.
	steps = append(steps,
		step{"Log in to GitHub", s.logIn},
		step{"Choose the " + role + " role", s.writeRole},
	)
	// A Mac is where SSH sessions start, not where they arrive.
	if !opts.MacOS {
		steps = append(steps, step{"Add SSH keys", s.addSSHKeys})
	}
	if opts.Tailnet {
		steps = append(steps, step{"Join the tailnet", s.joinTailnet})
	}
	steps = append(steps,
		step{"Make " + opts.User + " Tailscale's operator", s.makeOperator},
		step{"Check the dotfiles", s.checkDotfiles},
	)
	// A Mac's LaunchAgents, such as the dotfiles' history watcher, run while
	// its user is logged in, with nothing to turn on. And zsh has been its
	// login shell since macOS 10.15, so there's none to set.
	if !opts.MacOS {
		steps = append(steps,
			step{"Turn on linger", s.enableLinger},
			step{"Set the login shell to " + filepath.Base(opts.Shell), s.setShell},
		)
	}
	steps = append(steps, step{"Adopt the dotfiles", s.adopt})

	// After them: wire what they installed.
	if role == Desktop {
		steps = append(steps,
			step{"Remove the bootstrap copy of atelier", s.removeBootstrapCore},
			step{"Put Atelier.app's server on the tailnet", s.serveApp},
		)
	} else {
		steps = append(steps,
			step{"Install the Atelier server", s.installServer},
			step{"Run Rex's server", s.runRex},
		)
	}
	if opts.Health != nil {
		steps = append(steps, step{"Check the services", s.checkHealth})
	}
	steps = append(steps, step{"Record that setup is done", func(context.Context) error {
		return os.WriteFile(filepath.Join(state, "setup-done"), nil, 0o644)
	}})

	for _, step := range steps {
		ui.Step(step.name)
		if err := step.run(ctx); err != nil {
			return &StepError{step.name, err}
		}
	}
	return nil
}

// chooseRole is the role Options asks for, or else the one chosen earlier,
// or else the platform's.
func chooseRole(opts Options) (string, error) {
	role := opts.Role
	if role == "" {
		role = RecordedRole(opts.Home)
	}
	if role == "" {
		role = Workstation
		if opts.MacOS {
			role = Desktop
		}
	}
	switch {
	case !slices.Contains(Roles, role):
		return "", fmt.Errorf("there's no %q role; a machine is a desktop or a workstation", role)
	case role == Desktop && !opts.MacOS:
		return "", errors.New("a desktop is a Mac; a Linux machine is a workstation")
	}
	return role, nil
}

type setup struct {
	opts Options
	ui   UI
	mise mise.Mise
	gh   gh.GH
	role string
	// onTailnet is whether the machine is on the tailnet, as
	// makeOperator found.
	onTailnet bool
	manager   *service.Manager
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
	s.gh = gh.GH{Path: path, Streams: s.opts.Streams}
	return nil
}

func (s *setup) logIn(ctx context.Context) error {
	if s.gh.LoggedIn(ctx) {
		s.ui.Already("gh is logged in to " + gh.Host)
		return nil
	}
	if s.opts.TokenStdin {
		if s.opts.Token == "" {
			return errors.New("no token on standard input")
		}
		return s.gh.LogIn(ctx, s.opts.Token)
	}
	for {
		code, err := s.opts.GitHub.Request(ctx)
		if err != nil {
			return err
		}
		s.ui.ShowCode(code)
		token, err := s.opts.GitHub.Wait(ctx, code)
		switch {
		case err == nil:
			return s.gh.LogIn(ctx, token)
		case !errors.Is(err, github.ErrExpired):
			return err
		}
		s.ui.Say("The code expired.")
		if !s.opts.Interactive {
			return err
		}
		if _, err := s.ui.Ask("Press Enter for a new code, or Ctrl-C to stop. "); err != nil {
			return err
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
	joined, err := tailscale.Joined(ctx)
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

// makeOperator makes the owner Tailscale's operator, so they change its
// settings without sudo, as `t3 pair --tailscale` does when it serves :443.
// It names the owner, never $USER, which sudo may have made root. A machine
// that joined the tailnet some other way, as a VM or a Mac does, gets it
// too, once it's on the tailnet.
//
// On a Mac, the Tailscale app already lets its user change Serve, and its
// command may not take an operator, so a failure there is only reported.
func (s *setup) makeOperator(ctx context.Context) error {
	joined, err := tailscale.Joined(ctx)
	if s.onTailnet = err == nil && joined; !s.onTailnet {
		s.ui.Already("this machine isn't on the tailnet; once it is, run setup again to wire Tailscale")
		return nil
	}
	if operator, err := tailscale.Operator(ctx); err == nil && operator == s.opts.User {
		s.ui.Already(s.opts.User + " is Tailscale's operator")
		return nil
	}
	err = s.asRoot(ctx, tailscale.Command(), "set", "--operator="+s.opts.User)
	if err != nil && s.opts.MacOS {
		s.ui.Say(fmt.Sprintf("Tailscale didn't take an operator (%v); a Mac's Tailscale app lets its user change Serve, so setup carries on.", err))
		return nil
	}
	return err
}

// checkDotfiles checks that the dotfiles repository exists, once gh is
// logged in, so a mistyped --dotfiles stops setup before it changes the
// machine further.
func (s *setup) checkDotfiles(ctx context.Context) error {
	if mise.Adopted(s.opts.Home) {
		s.ui.Already("the dotfiles are adopted")
		return nil
	}
	name, err := s.gh.RepoName(ctx, s.opts.Dotfiles)
	if err != nil {
		return err
	}
	s.opts.Dotfiles = name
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
// machine chose stay; another role is replaced, though what it set up stays
// until `mise bootstrap unapply` removes it.
func (s *setup) writeRole(context.Context) error {
	modules, err := mise.Modules(s.opts.Home)
	if err != nil {
		return err
	}
	if slices.Contains(modules, s.role) {
		s.ui.Already("~/.config/mise/miserc.local.toml chooses it")
		return nil
	}
	keep := []string{s.role}
	for _, module := range modules {
		if !slices.Contains(Roles, module) {
			keep = append(keep, module)
		} else {
			s.ui.Say(fmt.Sprintf("This machine was a %s. What that role set up stays until `mise bootstrap unapply %s` removes it.", module, module))
		}
	}
	return mise.SetModules(s.opts.Home, keep...)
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

// service returns this machine's Atelier service.
func (s *setup) service() (*service.Manager, error) {
	if s.manager != nil {
		return s.manager, nil
	}
	if s.opts.Service == nil {
		return nil, errors.New("setup wasn't told how to run the Atelier service")
	}
	cfg, err := s.opts.Service()
	if err != nil {
		return nil, err
	}
	cfg.Binary = CoreBinary(s.opts.Home)
	if s.manager, err = service.New(cfg); err != nil {
		return nil, err
	}
	return s.manager, nil
}

// removeBootstrapCore removes the atelier that install.sh installed with
// mise to run setup, once the desktop module has installed Atelier.app,
// which brings its own. Only the app's is then left on PATH, and it's always
// the same build as the app and the server it runs. The setup running now
// keeps running from the removed copy.
//
// It only removes the copy once the app's atelier is on PATH, as
// brew-cask: links it into /opt/homebrew/bin, so the machine is never left
// without one. Otherwise the copy stays, and `atelier doctor` reports it.
func (s *setup) removeBootstrapCore(ctx context.Context) error {
	m, err := s.service()
	if err != nil {
		return err
	}
	if !m.AppRunsServer() {
		return fmt.Errorf("Atelier.app, which runs a desktop's server, isn't in %s; the dotfiles' desktop module installs it with mise's brew-cask:. Check `mise bootstrap packages status`, then run setup again", m.AppPath)
	}
	version, err := s.mise.Installed(ctx, CoreTool)
	if err != nil {
		return err
	}
	if version == "" {
		s.ui.Already("only Atelier.app's atelier is installed")
		return nil
	}
	path, resolved := s.commandOutsideMise()
	switch {
	case path == "":
		s.ui.Say("No atelier outside mise is on PATH, so the bootstrap copy stays; the desktop module's brew-cask: links Atelier.app's into /opt/homebrew/bin. Check `mise bootstrap packages status`, then run setup again. `atelier doctor` reports the copy until then.")
		return nil
	case !strings.HasPrefix(resolved, evalSymlinks(m.AppPath)+string(filepath.Separator)):
		s.ui.Say(fmt.Sprintf("%s, the first atelier on PATH outside mise, is %s, not Atelier.app's, so the bootstrap copy stays. Remove that one, then run setup again. `atelier doctor` reports the copy until then.", path, resolved))
		return nil
	}
	return s.mise.Uninstall(ctx, CoreTool)
}

// commandOutsideMise finds the first atelier on PATH that mise didn't
// install, skipping mise's shims and installs, and where its links lead;
// "" when there's none.
func (s *setup) commandOutsideMise() (path, resolved string) {
	misePrefix := filepath.Join(s.opts.Home, ".local", "share", "mise") + string(filepath.Separator)
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" || strings.HasPrefix(filepath.Clean(dir)+string(filepath.Separator), misePrefix) {
			continue
		}
		path := filepath.Join(dir, "atelier")
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			continue
		}
		if info, err := os.Stat(resolved); err == nil && info.Mode().IsRegular() {
			return path, resolved
		}
	}
	return "", ""
}

// evalSymlinks is path with its links followed, or path when they can't be.
func evalSymlinks(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return path
}

// serveApp points Tailscale Serve's :8443 at the server Atelier.app runs.
// The app runs the server itself, so `atelier server install` only removes a
// LaunchAgent an earlier install wrote, which would keep the app's from
// loading.
func (s *setup) serveApp(ctx context.Context) error {
	m, err := s.service()
	if err != nil {
		return err
	}
	result, err := m.Install(ctx, false)
	if err != nil {
		return err
	}
	if result.Removed != "" {
		s.ui.Say("Removed " + result.Removed + ", which an earlier `atelier server install` wrote. Run `atelier-mac restart`, so Atelier.app runs the server.")
	}
	return s.serve(ctx, m, service.ServePort, m.ServeSocket)
}

// installServer runs the workstation module's atelier as this machine's
// service, as `atelier server install` does, and points Tailscale Serve's
// :8443 at it.
func (s *setup) installServer(ctx context.Context) error {
	m, err := s.service()
	if err != nil {
		return err
	}
	if _, err := os.Stat(m.Binary); err != nil {
		return fmt.Errorf("the dotfiles' workstation module installs atelier (%s), but it isn't at %s; check `mise ls %s`, then run setup again", CoreTool, m.Binary, CoreTool)
	}
	_, installed, err := m.Ensure(ctx)
	if err != nil {
		return err
	}
	if !installed {
		s.ui.Already(m.Unit() + " is installed and running")
	}
	return s.serve(ctx, m, service.ServePort, m.ServeSocket)
}

// runRex runs Rex's server, which the workstation module installs, as
// rex.service on Linux, or the dev.atelier.rex LaunchAgent on a Mac, and
// points Tailscale Serve's :7297 at its socket, for the Rex apps on other
// machines. Rex is released on its own schedule, so a machine without it
// carries on without its server.
//
// A Mac's Tailscale app may be sandboxed away from a socket in its user's
// home, so there a Serve mapping that fails is only reported, and `atelier
// doctor` reports :7297 until it's made.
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
	if !changed {
		s.ui.Already(m.RexUnit() + " is installed")
	}
	err = s.serve(ctx, m, service.RexServePort, m.RexServeSocket())
	if err != nil && s.opts.MacOS {
		s.ui.Say(fmt.Sprintf("Tailscale Serve's :%s isn't pointed at Rex's socket, so the Rex apps on other machines can't reach this one: %v. A sandboxed Tailscale app may not reach %s. `atelier doctor` reports :%s until it's mapped.", service.RexServePort, err, m.RexServeSocket(), service.RexServePort))
		return nil
	}
	return err
}

// serve points Tailscale Serve's HTTPS port at a socket, unless it already
// does. It never takes a port from something else. On Linux it runs as
// root, since some versions of tailscaled let only root point Serve at a
// socket; on a Mac, as the user, whom the Tailscale app lets.
func (s *setup) serve(ctx context.Context, m *service.Manager, port, socket string) error {
	if !s.onTailnet {
		s.ui.Say("This machine isn't on the tailnet, so Tailscale Serve's :" + port + " is left for a later run of setup.")
		return nil
	}
	target := tailscale.UnixTarget(socket)
	proxy, ok, err := m.ServeProxy(ctx, port)
	switch {
	case err != nil:
		return err
	case ok && proxy == target:
		s.ui.Already("Tailscale Serve's :" + port + " points at " + socket)
		return nil
	case ok:
		return fmt.Errorf("Tailscale Serve's :%s points at %s, not %s, so it's left alone; turn it off with `sudo tailscale serve --https=%s off`, then run setup again", port, proxy, socket, port)
	}
	args := tailscale.ServeArgs(port, socket)
	if s.opts.MacOS {
		_, err := m.Runner.Output(ctx, "tailscale", args...)
		return err
	}
	return s.asRoot(ctx, append([]string{"tailscale"}, args...)...)
}

// checkHealth shows how the services setup wired are doing. Rex and T3 Code
// are released on their own schedules, so what it finds is reported, and
// never stops setup.
func (s *setup) checkHealth(ctx context.Context) error {
	for _, line := range s.opts.Health(ctx, s.role) {
		s.ui.Say(line)
	}
	return nil
}

// asRoot runs a command with sudo, which may ask for a password unless a
// token came on standard input.
func (s *setup) asRoot(ctx context.Context, args ...string) error {
	if s.opts.TokenStdin {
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

func nonEmpty(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Size() > 0
}
