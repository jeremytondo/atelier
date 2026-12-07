// Package service runs the Atelier server as a managed service for the
// machine's user, and exposes its serve.sock to the tailnet:
//
//   - Linux: a systemd user unit, atelier.service, at
//     $XDG_CONFIG_HOME/systemd/user/atelier.service
//     (~/.config/systemd/user by default)
//   - macOS: a launchd LaunchAgent labeled dev.atelier.server, at
//     ~/Library/LaunchAgents/dev.atelier.server.plist, logging to
//     ~/Library/Logs/Atelier/server.log; or, on a Mac with Atelier.app,
//     the agent the app carries, which install leaves to the app (see
//     AppAgent)
//
// Either way, Tailscale Serve proxies HTTPS on :8443 to serve.sock. The
// service definitions are rendered from templates, and every program the
// package drives (systemctl, launchctl, journalctl, tail, tailscale) runs
// through a Runner, so tests never touch the machine's services. Systemd
// and Launchd drive any user service, not only Atelier's.
package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/rpc"
)

// Platform is the operating system whose service manager runs the server.
type Platform string

const (
	Linux Platform = "linux"
	MacOS Platform = "darwin"
)

const (
	// UnitName is the systemd user unit's name.
	UnitName = "atelier.service"
	// Label is the launchd LaunchAgent's label.
	Label = "dev.atelier.server"
	// ServePort is the port Tailscale Serve exposes serve.sock on.
	ServePort = client.ServePort
)

// pingTimeout bounds each socket check status makes.
const pingTimeout = 2 * time.Second

// Config describes the machine and the server the service runs.
type Config struct {
	Platform Platform
	Home     string
	// ConfigHome is $XDG_CONFIG_HOME; empty means ~/.config.
	ConfigHome string
	// UID is the user's ID, which names their launchd domain.
	UID int
	// Binary is the absolute path of the atelier binary the service runs.
	// Only Install needs it.
	Binary string
	// Socket and ServeSocket are the server's server.sock and serve.sock.
	// Only Install, Status and Uninstall's Tailscale step need them.
	Socket      string
	ServeSocket string
	// Path is $PATH for the server on macOS, where launchd's own is too
	// bare to find tailscale. systemd's is left as is.
	Path string
	// Executable is this atelier binary's own path, with symlinks resolved,
	// and Applications the folders an installed Atelier.app may be in, such
	// as /Applications and ~/Applications. On macOS they tell whether
	// Atelier.app runs the server; see AppAgent. Either may be empty.
	Executable   string
	Applications []string
	Runner       Runner
	// Ping calls server.ping on the socket at path. Nil uses the client.
	Ping func(ctx context.Context, path string) error
}

// Manager installs and drives the service.
type Manager struct {
	Config
}

// New returns a manager for cfg.
func New(cfg Config) (*Manager, error) {
	if cfg.Platform != Linux && cfg.Platform != MacOS {
		return nil, unsupported(cfg.Platform)
	}
	if !filepath.IsAbs(cfg.Home) {
		return nil, fmt.Errorf("the service needs an absolute home directory, not %q", cfg.Home)
	}
	if cfg.Runner == nil {
		return nil, errors.New("service: no Runner")
	}
	if cfg.Ping == nil {
		cfg.Ping = ping
	}
	return &Manager{cfg}, nil
}

func unsupported(p Platform) error {
	return rpc.Errorf(rpc.CodeNotSupported, "the Atelier server runs as a service on Linux (systemd) and macOS (launchd), not on %q", p)
}

// needPaths checks that the paths an operation uses are absolute.
func needPaths(paths map[string]string) error {
	for _, name := range slices.Sorted(maps.Keys(paths)) {
		if !filepath.IsAbs(paths[name]) {
			return fmt.Errorf("the service needs an absolute path for %s, not %q", name, paths[name])
		}
	}
	return nil
}

// UnitPath is where the service's definition lives.
func (m *Manager) UnitPath() string {
	if m.Platform == MacOS {
		return filepath.Join(m.Home, "Library", "LaunchAgents", Label+".plist")
	}
	config := m.ConfigHome
	if !filepath.IsAbs(config) {
		// XDG says to ignore a relative $XDG_CONFIG_HOME.
		config = filepath.Join(m.Home, ".config")
	}
	return filepath.Join(config, "systemd", "user", UnitName)
}

// LogPath is where launchd writes the server's output on macOS. On Linux
// the journal keeps it.
func (m *Manager) LogPath() string {
	return filepath.Join(m.Home, "Library", "Logs", "Atelier", "server.log")
}

// ServiceManager names the service manager: systemd or launchd.
func (m *Manager) ServiceManager() string {
	if m.Platform == MacOS {
		return "launchd"
	}
	return "systemd"
}

// Unit is the service's name in its manager.
func (m *Manager) Unit() string {
	if m.Platform == MacOS {
		return Label
	}
	return UnitName
}

// Controller drives the service in this platform's manager.
func (m *Manager) Controller() Controller {
	if m.Platform == MacOS {
		return m.launchd()
	}
	return Systemd{Unit: UnitName, Path: m.UnitPath(), Runner: m.Runner}
}

// unitFile is what's at UnitPath.
type unitFile int

const (
	fileMissing unitFile = iota
	// fileManaged is a file install wrote.
	fileManaged
	// fileForeign is someone else's file, which is left alone.
	fileForeign
)

func (m *Manager) unitFile() (unitFile, error) {
	data, err := os.ReadFile(m.UnitPath())
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fileMissing, nil
	case err != nil:
		return fileMissing, err
	case strings.Contains(string(data), marker):
		return fileManaged, nil
	}
	return fileForeign, nil
}

func (m *Manager) foreignMessage() string {
	return fmt.Sprintf("%s wasn't installed by atelier, so it's left alone; move it aside, then try again", m.UnitPath())
}

// requireFile fails unless the unit file is install's; missing is fine when
// allowMissing is set.
func (m *Manager) requireFile(allowMissing bool) (unitFile, error) {
	file, err := m.unitFile()
	switch {
	case err != nil:
		return file, err
	case file == fileForeign:
		return file, rpc.NewError(rpc.CodeRefused, m.foreignMessage())
	case file == fileMissing && !allowMissing:
		return file, rpc.Errorf(rpc.CodeNotFound, "the Atelier server isn't installed as a service (no %s); run `atelier server install`", m.UnitPath())
	}
	return file, nil
}

// ServeMapping is Tailscale Serve's mapping for serve.sock.
type ServeMapping struct {
	HTTPSPort string `json:"https_port"`
	// Target is the backend, unix:<serve.sock>.
	Target string `json:"target"`
}

// InstallResult is what Install did.
type InstallResult struct {
	Platform Platform `json:"platform"`
	Manager  string   `json:"manager"`
	Unit     string   `json:"unit"`
	UnitPath string   `json:"unit_path"`
	Command  []string `json:"command,omitempty" doc:"The server's command line; absent when Atelier.app runs the server."`
	// Serve is nil when Tailscale Serve was skipped.
	Serve *ServeMapping `json:"tailscale_serve"`
	// AppAgent is the plist of Atelier.app's agent, when the app runs the
	// server and install wrote nothing; UnitPath is the same.
	AppAgent string `json:"app_agent,omitempty"`
	// Notes are what was left alone, and why.
	Notes []string `json:"notes,omitempty"`
}

// Install writes the service's definition, (re)starts the service so it runs
// now and at every login, then, if serve is set, points Tailscale Serve's
// :8443 at serve.sock. It refuses, before changing anything, when :8443
// already proxies somewhere else. Running it again updates an earlier install.
//
// On a Mac whose Atelier.app runs the server it writes and starts nothing,
// and only points Serve at serve.sock; see AppAgent.
func (m *Manager) Install(ctx context.Context, serve bool) (InstallResult, error) {
	if agent := m.AppAgent(ctx); agent != "" {
		return m.installBesideApp(ctx, serve, agent)
	}
	result := InstallResult{Platform: m.Platform, Manager: m.ServiceManager(), Unit: m.Unit(), UnitPath: m.UnitPath(), Command: m.args()}
	if err := needPaths(map[string]string{"binary": m.Binary, "server.sock": m.Socket, "serve.sock": m.ServeSocket}); err != nil {
		return result, err
	}
	content, err := m.Render()
	if err != nil {
		return result, err
	}
	if _, err := m.requireFile(true); err != nil {
		return result, err
	}
	if serve {
		if err := m.serveFree(ctx); err != nil {
			return result, err
		}
	}
	if err := m.Controller().Install(ctx, content); err != nil {
		return result, err
	}
	if !serve {
		return result, nil
	}
	if err := m.serve(ctx); err != nil {
		return result, err
	}
	result.Serve = &ServeMapping{HTTPSPort: ServePort, Target: m.serveTarget()}
	return result, nil
}

// serveTarget is Tailscale Serve's name for serve.sock.
func (m *Manager) serveTarget() string { return tailscale.UnixTarget(m.ServeSocket) }

// serveFree refuses when :8443 already proxies something other than
// serve.sock: install never takes it from something else. A config that
// can't be read is left for serve to fail on, with a better explanation.
func (m *Manager) serveFree(ctx context.Context) error {
	if config, err := m.serveConfig(ctx); err == nil {
		if proxy, ok := config.Proxy(ServePort); ok && proxy != m.serveTarget() {
			return rpc.Errorf(rpc.CodeRefused, "Tailscale Serve's :%s already points at %s, not this server's serve.sock, so it's left alone; turn it off with `tailscale serve --https=%s off` and run `atelier server install` again, or install with --no-serve", ServePort, proxy, ServePort)
		}
	}
	return nil
}

// serve points Tailscale Serve's :8443 at serve.sock, once serveFree has
// said it may.
func (m *Manager) serve(ctx context.Context) error {
	args := tailscale.ServeArgs(ServePort, m.ServeSocket)
	if _, err := m.Runner.Output(ctx, "tailscale", args...); err != nil {
		return serveError(err, "atelier server install", args)
	}
	return nil
}

// UninstallResult is what Uninstall did.
type UninstallResult struct {
	Platform Platform `json:"platform"`
	Unit     string   `json:"unit"`
	// Removed is the unit file, if there was one to remove.
	Removed string `json:"removed,omitempty"`
	// ServeRemoved means :8443 pointed at serve.sock, and no longer does.
	ServeRemoved bool `json:"tailscale_serve_removed"`
	// Notes are what was left alone, and why.
	Notes []string `json:"notes"`
}

// Uninstall reverses Install: if serve is set, it turns off Tailscale
// Serve's :8443 when that points at serve.sock; then it stops and disables
// the service, and removes the unit file. It only removes what install
// wrote, and running it again does nothing. The logs are kept. When both
// steps fail, the error carries both, with the service's code.
//
// Atelier.app's agent is never touched: on a Mac with the app, uninstall
// removes only an agent an earlier install wrote, which is how such a Mac
// gets rid of the conflict, and launchd is asked to stop it only when what
// it has loaded came from that file.
func (m *Manager) Uninstall(ctx context.Context, serve bool) (UninstallResult, error) {
	result := UninstallResult{Platform: m.Platform, Unit: m.Unit(), Notes: []string{}}
	if serve {
		if err := needPaths(map[string]string{"serve.sock": m.ServeSocket}); err != nil {
			return result, err
		}
	}
	file, err := m.requireFile(true)
	if err != nil {
		return result, err
	}

	// Tailscale first: once the server is gone, nothing should route to it.
	var serveErr error
	if serve {
		serveErr = m.serveOff(ctx, &result)
	} else {
		result.Notes = append(result.Notes, "Tailscale Serve was left as is (--no-serve)")
	}

	var serviceErr error
	if file == fileManaged {
		if serviceErr = m.Controller().Uninstall(ctx); serviceErr == nil {
			result.Removed = m.UnitPath()
		}
	} else {
		result.Notes = append(result.Notes, fmt.Sprintf("no %s to remove", m.UnitPath()))
	}
	if agent := m.AppAgent(ctx); agent != "" {
		note := fmt.Sprintf("Atelier.app's agent (%s) runs the server and was left alone; it goes with the app", agent)
		if result.Removed != "" {
			note += "; reopen Atelier (`atelier-mac restart`) so it starts its server, if launchd ran the removed one"
		}
		result.Notes = append(result.Notes, note)
	}
	return result, joinErrors(serviceErr, serveErr)
}

// joinErrors returns nil, or one *rpc.Error with the first failure's code
// and every failure's message.
func joinErrors(errs ...error) error {
	var first *rpc.Error
	for _, err := range errs {
		if err == nil {
			continue
		}
		rpcErr := rpc.AsError(err)
		if first == nil {
			first = rpcErr
			continue
		}
		first = rpc.NewError(first.Data.Code, first.Message+"; also, "+rpcErr.Error())
	}
	if first == nil {
		return nil
	}
	return first
}

// serveOff turns off :8443 if it points at serve.sock.
func (m *Manager) serveOff(ctx context.Context, result *UninstallResult) error {
	config, err := m.serveConfig(ctx)
	if err == nil {
		proxy, ok := config.Proxy(ServePort)
		switch {
		case !ok:
			result.Notes = append(result.Notes, "Tailscale Serve doesn't serve :"+ServePort)
			return nil
		case proxy != tailscale.UnixTarget(m.ServeSocket):
			result.Notes = append(result.Notes, fmt.Sprintf("Tailscale Serve's :%s points at %s, not this server's serve.sock, so it's left alone", ServePort, proxy))
			return nil
		}
		_, err = m.Runner.Output(ctx, "tailscale", tailscale.ServeOffArgs(ServePort)...)
	}
	switch {
	case err == nil:
		result.ServeRemoved = true
	case errors.Is(err, exec.ErrNotFound):
		result.Notes = append(result.Notes, "tailscale isn't installed, so there's no Tailscale Serve config to remove")
	case tailscaleDown(err):
		result.Notes = append(result.Notes, fmt.Sprintf("Tailscale isn't running or logged in (%v), so :%s isn't served now; once it is, check `tailscale serve status` and turn :%s off with `tailscale serve --https=%s off` if it still points at serve.sock", err, ServePort, ServePort, ServePort))
	default:
		return serveError(err, "atelier server uninstall", tailscale.ServeOffArgs(ServePort))
	}
	return nil
}

// tailscaleDown reports whether a tailscale command failed because
// tailscaled isn't running or isn't logged in.
func tailscaleDown(err error) bool {
	msg := strings.ToLower(err.Error())
	for _, s := range []string{"failed to connect to local tailscale", "doesn't appear to be running", "is tailscale running", "logged out", "needslogin", "needs login"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

func (m *Manager) serveConfig(ctx context.Context) (tailscale.ServeConfig, error) {
	out, err := m.Runner.Output(ctx, "tailscale", tailscale.ServeStatusArgs()...)
	if err != nil {
		return tailscale.ServeConfig{}, err
	}
	return tailscale.ParseServeConfig([]byte(out))
}

// Start starts the installed service, or the server Atelier.app's agent
// runs on a Mac without one.
func (m *Manager) Start(ctx context.Context) error {
	if _, err := m.requireFile(false); err != nil {
		if agent := m.besideApp(ctx, err); agent != "" {
			return m.startBesideApp(ctx, agent)
		}
		return err
	}
	return m.Controller().Start(ctx)
}

// Stop stops the installed service, or the server Atelier.app's agent runs
// on a Mac without one. It starts again at the next login, or with Start.
func (m *Manager) Stop(ctx context.Context) error {
	if _, err := m.requireFile(false); err != nil {
		if agent := m.besideApp(ctx, err); agent != "" {
			return m.stopBesideApp(ctx)
		}
		return err
	}
	return m.Controller().Stop(ctx)
}

// besideApp is Atelier.app's agent when err says install wrote no agent and
// the app runs the server instead, or "".
func (m *Manager) besideApp(ctx context.Context, err error) string {
	if rpc.AsError(err).Data.Code != rpc.CodeNotFound {
		return ""
	}
	return m.AppAgent(ctx)
}

// Logs writes the server's log to stdout: the last lines lines, then, if
// follow is set, new ones as they come.
func (m *Manager) Logs(ctx context.Context, stdout, stderr io.Writer, lines int, follow bool) error {
	if lines < 0 {
		return rpc.Errorf(rpc.CodeBadRequest, "-n %d is negative", lines)
	}
	return m.Controller().Logs(ctx, stdout, stderr, lines, follow)
}

// SocketStatus is whether a socket answers.
type SocketStatus struct {
	Path      string `json:"path"`
	Answering bool   `json:"answering" doc:"Whether an Atelier server answered server.ping there. serve.sock refuses local callers, which counts as answering."`
	Error     string `json:"error,omitempty"`
}

// ServeStatus is what Tailscale Serve does with :8443.
type ServeStatus struct {
	HTTPSPort string `json:"https_port"`
	// Target is the backend :8443 proxies to, if any.
	Target string `json:"target,omitempty"`
	// Configured means Target is this server's serve.sock.
	Configured bool   `json:"configured"`
	Error      string `json:"error,omitempty"`
}

// Status describes the service.
type Status struct {
	Platform  Platform `json:"platform"`
	Manager   string   `json:"manager"`
	Unit      string   `json:"unit"`
	UnitPath  string   `json:"unit_path"`
	Installed bool     `json:"installed" doc:"Whether install's service, or on a Mac Atelier.app's agent, runs the server."`
	// AppAgent is the plist of Atelier.app's agent, when the app runs the
	// server; UnitPath is the same.
	AppAgent string `json:"app_agent,omitempty"`
	// Conflict says why the service install wrote, or someone else's file
	// in its place, competes with Atelier.app's agent, and what to do.
	Conflict string `json:"conflict,omitempty"`
	// State is systemd's ActiveState (active, inactive, failed, ...), or its
	// LoadState when the unit isn't loaded (not-found, masked, ...); or
	// launchd's state (running, waiting, ...) or not_loaded; unknown when
	// it can't be read.
	State string `json:"state"`
	// Detail is systemd's SubState and whether the unit is enabled, or
	// launchd's pid.
	Detail string `json:"detail,omitempty"`
	// PID is the service's main process, or 0 when it has none.
	PID int `json:"pid,omitempty"`
	// LoadedFrom is the plist launchd loaded the service from, on macOS.
	LoadedFrom     string       `json:"loaded_from,omitempty"`
	StateError     string       `json:"state_error,omitempty"`
	ServerSocket   SocketStatus `json:"server_socket"`
	ServeSocket    SocketStatus `json:"serve_socket"`
	TailscaleServe ServeStatus  `json:"tailscale_serve"`
}

// Status reports the service's state, whether its sockets answer, and what
// Tailscale Serve does with :8443. Each part that can't be read says why.
func (m *Manager) Status(ctx context.Context) (Status, error) {
	s := Status{Platform: m.Platform, Manager: m.ServiceManager(), Unit: m.Unit(), UnitPath: m.UnitPath()}
	if err := needPaths(map[string]string{"server.sock": m.Socket, "serve.sock": m.ServeSocket}); err != nil {
		return s, err
	}
	file, err := m.unitFile()
	if err != nil {
		return s, err
	}
	s.Installed = file == fileManaged
	agent := m.AppAgent(ctx)
	if agent != "" {
		s.Installed, s.UnitPath, s.AppAgent = true, agent, agent
		s.Conflict = m.conflict(file, agent)
	}

	if state, err := m.Controller().State(ctx); err != nil {
		s.State, s.StateError = "unknown", err.Error()
	} else {
		s.State, s.Detail, s.PID, s.LoadedFrom = state.State, state.Detail, state.PID, state.Definition
		if file == fileForeign && agent == "" {
			// Someone else's file: describe it all the same.
			s.StateError = m.foreignMessage()
		}
	}
	s.ServerSocket = m.check(ctx, m.Socket, false)
	// serve.sock refuses anyone Tailscale Serve didn't proxy, so a refusal
	// there means the server answered.
	s.ServeSocket = m.check(ctx, m.ServeSocket, true)

	s.TailscaleServe.HTTPSPort = ServePort
	config, err := m.serveConfig(ctx)
	if err != nil {
		s.TailscaleServe.Error = err.Error()
		return s, nil
	}
	if proxy, ok := config.Proxy(ServePort); ok {
		s.TailscaleServe.Target = proxy
		s.TailscaleServe.Configured = proxy == tailscale.UnixTarget(m.ServeSocket)
	}
	return s, nil
}

// check pings the socket at path. A refusal counts as answering when
// refusalAnswers is set.
func (m *Manager) check(ctx context.Context, path string, refusalAnswers bool) SocketStatus {
	ctx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()
	status := SocketStatus{Path: path}
	err := m.Ping(ctx, path)
	var rpcErr *rpc.Error
	switch {
	case err == nil:
		status.Answering = true
	case refusalAnswers && errors.As(err, &rpcErr) && rpcErr.Data.Code == rpc.CodeRefused:
		status.Answering = true
	default:
		status.Error = err.Error()
	}
	return status
}

// ping calls server.ping on the socket at path.
func ping(ctx context.Context, path string) error {
	target, err := client.Resolve(ctx, "unix://"+path)
	if err != nil {
		return err
	}
	c := client.New(target)
	defer c.Close()
	_, err = c.Call(ctx, "server.ping", nil)
	return err
}

// serveError explains a failed tailscale command, run with args, suggesting
// what to do before retry.
//
// `tailscale serve --help` doesn't say who may change the Serve config. A
// non-root user needs to be Tailscale's operator, and some tailscaled
// versions reportedly refuse unix: targets to anyone but root even then, so
// a permission failure offers both the operator fix and the command to run
// as root.
func serveError(err error, retry string, args []string) error {
	if errors.Is(err, exec.ErrNotFound) {
		return rpc.Errorf(rpc.CodeUnavailable, "tailscale isn't installed or isn't on PATH, so serve.sock can't be put on the tailnet; install Tailscale and run `%s` again, or pass --no-serve on a machine that stays off the tailnet", retry)
	}
	msg := err.Error()
	lower := strings.ToLower(msg)
	for _, s := range []string{"access denied", "must be root", "unauthorized", "permission denied", "not permitted", "operator"} {
		if strings.Contains(lower, s) {
			return rpc.Errorf(rpc.CodeRefused, "Tailscale won't let this user change its Serve config (%s). Either allow this user once with `sudo tailscale set --operator=$USER` and run `%s` again, or run it as root yourself: `sudo %s`", msg, retry, ShellJoin(append([]string{"tailscale"}, args...)))
		}
	}
	return rpc.Errorf(rpc.CodeUnavailable, "configuring Tailscale Serve failed (%s); check that Tailscale is running and logged in with `tailscale status`, then run `%s` again", msg, retry)
}

// ShellJoin joins args into a command line a POSIX shell reads back as
// args, single-quoting those it would split or expand.
func ShellJoin(args []string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		if arg == "" || strings.ContainsAny(arg, " \t\n\"'\\$`;&|<>()*?[]{}~#!") {
			arg = "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
		}
		quoted[i] = arg
	}
	return strings.Join(quoted, " ")
}
