// Package service runs the Atelier server as a managed service for the
// machine's user:
//
//   - Linux: a systemd user unit, atelier.service, at
//     $XDG_CONFIG_HOME/systemd/user/atelier.service
//     (~/.config/systemd/user by default)
//   - macOS: a launchd LaunchAgent labeled dev.atelier.server, at
//     ~/Library/LaunchAgents/dev.atelier.server.plist, logging to
//     ~/Library/Logs/Atelier/server.log; or, on a Mac with Atelier.app,
//     the agent the app carries (see AppRunsServer)
//
// Either way, the server listens on the tailnet itself, on :8443 at the
// machine's tailnet addresses. Install also turns off any legacy Tailscale
// Serve :8443 rule (see RemoveOldServe). The service definitions are rendered from
// templates, and every program the package drives (systemctl, launchctl,
// journalctl, tail, tailscale) runs through a Runner, so tests never touch
// the machine's services. Systemd and Launchd drive any user service, not
// only Atelier's.
package service

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/socket"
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
	// ServePort is the server's tailnet listener port, socket.TailnetPort.
	ServePort = socket.TailnetPort
)

// pingTimeout bounds asking the server its status.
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
	// Socket is the server's server.sock. Only Install and Status need it.
	Socket string
	// SudoServe, when set, runs `tailscale` with args as root, to change
	// Tailscale Serve on Linux, where some versions of tailscaled let only
	// root point Serve at a socket. atelier setup sets it.
	SudoServe func(ctx context.Context, args ...string) error
	// AppPath is where Atelier.app is installed on a Mac, normally
	// DefaultAppPath; see AppRunsServer. Empty means there's none.
	AppPath string
	Runner  Runner
	// ServerStatus calls server.status on the socket at path. Nil uses the
	// client.
	ServerStatus func(ctx context.Context, path string) (server.Status, error)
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
	if cfg.ServerStatus == nil {
		cfg.ServerStatus = serverStatus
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

// InstallResult is what Install did.
type InstallResult struct {
	Platform Platform `json:"platform"`
	Manager  string   `json:"manager"`
	Unit     string   `json:"unit"`
	UnitPath string   `json:"unit_path"`
	Command  []string `json:"command,omitempty" doc:"The server's command line; absent when Atelier.app runs the server."`
	// ServeRemoved reports whether install turned off a legacy Tailscale Serve
	// :8443 rule (see RemoveOldServe).
	ServeRemoved bool `json:"tailscale_serve_removed,omitempty"`
	// Notes are what install left alone, and why.
	Notes []string `json:"notes,omitempty"`
	// AppRunsServer means Atelier.app's agent, at UnitPath, runs the server,
	// so install wrote and started nothing.
	AppRunsServer bool `json:"app_runs_server,omitempty"`
	// Removed is the agent an earlier install wrote, which install removes
	// once Atelier.app runs the server.
	Removed string `json:"removed,omitempty"`
}

// Install writes the service's definition and (re)starts the service, so
// it runs now and at every login. Before that, if serve is set, it frees
// :8443 with RemoveOldServe. Running it again updates an earlier install.
// When Atelier.app runs the server, it only does that; see installBesideApp.
func (m *Manager) Install(ctx context.Context, serve bool) (InstallResult, error) {
	if m.AppRunsServer() {
		return m.installBesideApp(ctx, serve)
	}
	result := InstallResult{Platform: m.Platform, Manager: m.ServiceManager(), Unit: m.Unit(), UnitPath: m.UnitPath(), Command: m.args()}
	if err := needPaths(map[string]string{"binary": m.Binary, "server.sock": m.Socket}); err != nil {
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
		if err := result.removeOldServe(ctx, m); err != nil {
			return result, err
		}
	}
	return result, m.Controller().Install(ctx, content)
}

// removeOldServe calls RemoveOldServe and records its outcome on result.
func (result *InstallResult) removeOldServe(ctx context.Context, m *Manager) error {
	removed, note, err := m.RemoveOldServe(ctx, "atelier server install")
	result.ServeRemoved = removed
	if note != "" {
		result.Notes = append(result.Notes, note)
	}
	return err
}

// Ensure is Install without Tailscale, for atelier setup, which calls
// RemoveOldServe separately. It restarts the server only when its definition
// changed, so a run that changes nothing doesn't cut short what the server
// is doing; otherwise it only enables and starts it. Install, which a person
// runs, always restarts it. Ensure reports whether the definition changed.
func (m *Manager) Ensure(ctx context.Context) (bool, error) {
	if err := needPaths(map[string]string{"binary": m.Binary, "server.sock": m.Socket}); err != nil {
		return false, err
	}
	content, err := m.Render()
	if err != nil {
		return false, err
	}
	if _, err := m.requireFile(true); err != nil {
		return false, err
	}
	return ensure(ctx, m.Controller(), m.UnitPath(), content)
}

// ensure runs the service ctl drives from definition, at path. An
// unchanged definition is only enabled and started, which leaves a
// running service alone and puts back one that was disabled or stopped;
// a changed one is installed, which restarts the service. It reports
// whether the definition changed.
func ensure(ctx context.Context, ctl Controller, path string, definition []byte) (bool, error) {
	current, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if bytes.Equal(current, definition) {
		return false, ctl.Enable(ctx)
	}
	return true, ctl.Install(ctx, definition)
}

// ServeStatus reports what Tailscale Serve does with an HTTPS port, and
// whether it points at socket. A config that can't be read is its Error.
func (m *Manager) ServeStatus(ctx context.Context, port, socket string) ServeStatus {
	s, err := m.serveStatus(ctx, port, socket)
	if err != nil {
		s.Error = err.Error()
	}
	return s
}

func (m *Manager) serveStatus(ctx context.Context, port, socket string) (ServeStatus, error) {
	s := ServeStatus{HTTPSPort: port}
	config, err := m.serveConfig(ctx)
	if err != nil {
		return s, err
	}
	use := config.Use(port)
	s.Served = use.Served
	if use.Served {
		s.Use = use.String()
	}
	if proxy, ok := config.Proxy(port); ok {
		s.Target, s.Configured = proxy, proxy == tailscale.UnixTarget(socket)
	}
	return s, nil
}

// serveConfig reads Tailscale Serve's config.
func (m *Manager) serveConfig(ctx context.Context) (tailscale.ServeConfig, error) {
	out, err := m.Runner.Output(ctx, "tailscale", tailscale.ServeStatusArgs()...)
	if err != nil {
		return tailscale.ServeConfig{}, err
	}
	return tailscale.ParseServeConfig([]byte(out))
}

// EnsureServe points Tailscale Serve's HTTPS port at socket, for atelier
// setup, unless it already does, and reports whether it changed Serve. It
// never takes a port that points somewhere else. With SudoServe set, it
// changes Serve as root.
func (m *Manager) EnsureServe(ctx context.Context, port, socket string) (bool, error) {
	s, err := m.serveStatus(ctx, port, socket)
	switch {
	case err != nil:
		return false, serveError(err, "atelier setup", tailscale.ServeStatusArgs())
	case s.Configured:
		return false, nil
	case s.Target != "":
		return false, rpc.Errorf(rpc.CodeRefused, "Tailscale Serve's :%s points at %s, not %s, so it's left alone; turn it off with `sudo tailscale serve --https=%s off`, then run `atelier setup` again", port, s.Target, socket, port)
	}
	return true, m.tailscaleServe(ctx, "atelier setup", tailscale.ServeArgs(port, socket))
}

// tailscaleServe runs `tailscale` with args to update Serve, as root when
// SudoServe is set; any error tells the user to re-run the `retry` command.
func (m *Manager) tailscaleServe(ctx context.Context, retry string, args []string) error {
	var err error
	if m.SudoServe != nil {
		err = m.SudoServe(ctx, append([]string{"tailscale"}, args...)...)
	} else {
		_, err = m.Runner.Output(ctx, "tailscale", args...)
	}
	if err != nil {
		return serveError(err, retry, args)
	}
	return nil
}

// socketNamed reports whether a Tailscale Serve backend is a Unix socket
// named name, wherever it is.
func socketNamed(target, name string) bool {
	path, ok := strings.CutPrefix(target, "unix:")
	return ok && filepath.Base(path) == name
}

// oldServeRule reports whether a Serve port matches the legacy serve.sock rule
// (see RemoveOldServe).
func oldServeRule(use tailscale.PortUse) bool {
	return use.HTTPSOnly && len(use.Handlers) == 1 && socketNamed(use.Handlers["/"], "serve.sock")
}

// RemoveOldServe turns off Tailscale Serve's :8443 when it still holds the
// legacy rule an older server set up (HTTPS `/` proxied to `serve.sock`, from
// before the server listened on the tailnet directly): Serve intercepts :8443
// before the server's own listener sees a connection. It reports whether it
// turned the rule off. Anything else Serve serves on :8443 is refused and left
// alone. When Tailscale isn't installed or running, there's nothing to turn
// off now, which `note` explains. `retry` is the command to run again. This
// migration can be removed once no machine runs a pre-direct-tailnet server.
func (m *Manager) RemoveOldServe(ctx context.Context, retry string) (removed bool, note string, err error) {
	removed, note, taken, err := m.removeOldServe(ctx, retry)
	if taken != "" {
		return false, "", rpc.Errorf(rpc.CodeRefused, "Tailscale Serve's :%s serves %s, which keeps the tailnet from the Atelier server listening there, so it's left alone; turn it off with `tailscale serve --https=%s off` (and any other rule on :%s), then run `%s` again", ServePort, taken, ServePort, ServePort, retry)
	}
	return removed, note, err
}

// removeOldServe implements RemoveOldServe, returning any non-legacy Serve
// config on :8443 in `taken` rather than refusing it.
func (m *Manager) removeOldServe(ctx context.Context, retry string) (removed bool, note, taken string, err error) {
	down := func(err error) string {
		return fmt.Sprintf("Tailscale isn't running or logged in (%v), so Tailscale Serve's :%s can't be checked now; once it is, run `%s` again, or `tailscale serve --https=%s off` if it still points at serve.sock", err, ServePort, retry, ServePort)
	}
	config, err := m.serveConfig(ctx)
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return false, "tailscale isn't installed, so there's no Tailscale Serve config to change", "", nil
	case err != nil && tailscaleDown(err):
		return false, down(err), "", nil
	case err != nil:
		return false, "", "", serveError(err, retry, tailscale.ServeStatusArgs())
	}
	use := config.Use(ServePort)
	switch {
	case !use.Served:
		return false, "", "", nil
	case !oldServeRule(use):
		return false, "", use.String(), nil
	}
	if err := m.tailscaleServe(ctx, retry, tailscale.ServeOffArgs(ServePort)); err != nil {
		if tailscaleDown(err) {
			return false, down(err), "", nil
		}
		return false, "", "", err
	}
	return true, "", "", nil
}

// UninstallResult is what Uninstall did.
type UninstallResult struct {
	Platform Platform `json:"platform"`
	Unit     string   `json:"unit"`
	// Removed is the unit file, if there was one to remove.
	Removed string `json:"removed,omitempty"`
	// ServeRemoved reports whether Uninstall turned off a legacy Serve :8443
	// rule (see RemoveOldServe).
	ServeRemoved bool `json:"tailscale_serve_removed"`
	// Notes are what was left alone, and why.
	Notes []string `json:"notes"`
}

// Uninstall stops and disables the service, and removes the unit file. It
// only removes what install wrote, and running it again does nothing. The
// logs are kept. If serve is set, it first removes any legacy Serve :8443
// rule (see RemoveOldServe). When both steps fail, the error carries both,
// with the service's code.
func (m *Manager) Uninstall(ctx context.Context, serve bool) (UninstallResult, error) {
	result := UninstallResult{Platform: m.Platform, Unit: m.Unit(), Notes: []string{}}
	file, err := m.requireFile(true)
	if err != nil {
		return result, err
	}

	// Tailscale first: once the server is gone, nothing should route to it.
	var serveErr error
	if serve {
		var note, taken string
		result.ServeRemoved, note, taken, serveErr = m.removeOldServe(ctx, "atelier server uninstall")
		switch {
		case note != "":
			result.Notes = append(result.Notes, note)
		case taken != "":
			result.Notes = append(result.Notes, fmt.Sprintf("Tailscale Serve's :%s serves %s, not an older Atelier server's serve.sock, so it's left alone", ServePort, taken))
		}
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

// Start starts the installed service, or the server Atelier.app's agent runs.
func (m *Manager) Start(ctx context.Context) error {
	if m.AppRunsServer() {
		return m.startBesideApp(ctx, false)
	}
	if _, err := m.requireFile(false); err != nil {
		return err
	}
	return m.Controller().Start(ctx)
}

// Restart uses the service manager even when the server can't answer.
// Only the app can bootstrap its bundled agent.
func (m *Manager) Restart(ctx context.Context) error {
	if m.AppRunsServer() {
		if _, err := m.requireFile(true); err != nil {
			return err
		}
		return m.startBesideApp(ctx, true)
	}
	if _, err := m.requireFile(false); err != nil {
		return err
	}
	return m.Controller().Restart(ctx)
}

// Stop stops the installed service, or the server Atelier.app's agent runs.
// It starts again at the next login, or with Start.
func (m *Manager) Stop(ctx context.Context) error {
	if m.AppRunsServer() {
		return m.stopBesideApp(ctx)
	}
	if _, err := m.requireFile(false); err != nil {
		return err
	}
	return m.Controller().Stop(ctx)
}

// Logs writes the server's log to stdout: the last `lines` lines, then, if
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
	Answering bool   `json:"answering" doc:"Whether an Atelier server answered server.status there."`
	Error     string `json:"error,omitempty"`
}

// ServeStatus is what Tailscale Serve does with an HTTPS port.
type ServeStatus struct {
	HTTPSPort string `json:"https_port"`
	// Target is the backend the port proxies to, if any.
	Target string `json:"target,omitempty"`
	// Configured means Target is the socket asked about.
	Configured bool `json:"configured"`
	// Served means Serve takes the port at all, and Use says how.
	Served bool   `json:"served"`
	Use    string `json:"use,omitempty"`
	Error  string `json:"error,omitempty"`
}

// TailnetStatus is the server's tailnet listener, as its server.status
// describes it, and whether this machine is on the tailnet for it to
// listen on.
type TailnetStatus struct {
	OnTailnet bool   `json:"on_tailnet" doc:"Whether Tailscale is running and logged in here, as tailscale status says."`
	Endpoint  string `json:"endpoint" doc:"tailnet://:8443."`
	Listening bool   `json:"listening" doc:"Whether the server listens at every one of this machine's tailnet addresses."`
	// Addresses are where it listens, as host:port.
	Addresses []string `json:"addresses,omitempty"`
	Problem   string   `json:"problem,omitempty" doc:"Why it isn't listening at every tailnet address, or why that can't be told."`
	Warning   string   `json:"warning,omitempty" doc:"Why the server can't follow this machine's tailnet addresses now, while it stays bound where it is."`
}

// Describe says where the server listens on the tailnet, or why it
// doesn't.
func (t TailnetStatus) Describe() string {
	addrs := strings.Join(t.Addresses, ", ")
	var d string
	switch {
	case t.Listening:
		d = "listening at " + addrs
	case !t.OnTailnet:
		d = "off the tailnet"
	case addrs != "":
		d = "listening at " + addrs + " only: " + t.Problem
	case t.Problem != "":
		d = "not listening: " + t.Problem
	default:
		d = "not listening"
	}
	if t.Warning != "" {
		d += " (" + t.Warning + ")"
	}
	return d
}

// Status describes the service.
type Status struct {
	Platform  Platform `json:"platform"`
	Manager   string   `json:"manager"`
	Unit      string   `json:"unit"`
	UnitPath  string   `json:"unit_path"`
	Installed bool     `json:"installed" doc:"Whether install's service, or Atelier.app's agent, runs the server."`
	// AppRunsServer means Atelier.app's agent, at UnitPath, runs the server.
	AppRunsServer bool `json:"app_runs_server,omitempty"`
	// State is systemd's ActiveState (active, inactive, failed, ...), or its
	// LoadState when the unit isn't loaded (not-found, masked, ...); or
	// launchd's state (running, waiting, ...) or not_loaded; unknown when
	// it can't be read.
	State string `json:"state"`
	// Detail is systemd's SubState and whether the unit is enabled, or
	// launchd's pid.
	Detail       string        `json:"detail,omitempty"`
	StateError   string        `json:"state_error,omitempty"`
	ServerSocket SocketStatus  `json:"server_socket"`
	Tailnet      TailnetStatus `json:"tailnet"`
}

// Status reports the service's state, whether server.sock answers, and
// where the server listens on the tailnet, as it says. Each part that
// can't be read says why.
func (m *Manager) Status(ctx context.Context) (Status, error) {
	s, _, err := m.Inspect(ctx, m.onTailnet(ctx))
	return s, err
}

// Inspect lets doctor share the tailnet probe and server.status reply
// across checks. A nil reply means no server answered.
func (m *Manager) Inspect(ctx context.Context, joined bool) (Status, *server.Status, error) {
	s := Status{Platform: m.Platform, Manager: m.ServiceManager(), Unit: m.Unit(), UnitPath: m.UnitPath()}
	if err := needPaths(map[string]string{"server.sock": m.Socket}); err != nil {
		return s, nil, err
	}
	file, err := m.unitFile()
	if err != nil {
		return s, nil, err
	}
	s.Installed = file == fileManaged
	if m.AppRunsServer() {
		s.Installed, s.AppRunsServer, s.UnitPath = true, true, m.appAgent()
	}

	if state, err := m.Controller().State(ctx); err != nil {
		s.State, s.StateError = "unknown", err.Error()
	} else {
		s.State, s.Detail = state.State, state.Detail
		if file == fileForeign {
			// Someone else's file: describe it all the same.
			s.StateError = m.foreignMessage()
		}
	}

	s.ServerSocket = SocketStatus{Path: m.Socket}
	s.Tailnet = TailnetStatus{Endpoint: "tailnet://:" + ServePort, OnTailnet: joined}
	pingCtx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()
	st, err := m.ServerStatus(pingCtx, m.Socket)
	if err != nil {
		s.ServerSocket.Error = err.Error()
		s.Tailnet.Problem = "the server doesn't answer on server.sock, so it can't say"
		return s, nil, nil
	}
	s.ServerSocket.Answering = true
	// An older server listens through Tailscale Serve's serve.sock, also
	// for the owner, but at tailnet-serve://.
	s.Tailnet.Problem = "the running server is an older atelier, with no tailnet:// listener; restart it, with `atelier server install` or, beside Atelier.app, `atelier mac restart`"
	// Since revision 7 an explicitly local server advertises only its
	// private socket. Even an offline tailnet normally has a listener entry.
	if st.APIRevision >= 7 && len(st.Listeners) == 1 && st.Listeners[0].Admission == server.PeerCredentials {
		s.Tailnet.Problem = "the server was started with --local-only"
	}
	for _, l := range st.Listeners {
		if strings.HasPrefix(l.Endpoint, "tailnet://") {
			s.Tailnet.Endpoint, s.Tailnet.Addresses, s.Tailnet.Problem, s.Tailnet.Warning = l.Endpoint, l.Addresses, l.Problem, l.Warning
			s.Tailnet.Listening = len(l.Addresses) > 0 && l.Problem == ""
		}
	}
	return s, &st, nil
}

// onTailnet reports whether Tailscale is running and logged in here.
func (m *Manager) onTailnet(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()
	out, err := m.Runner.Output(ctx, "tailscale", "status", "--json")
	if err != nil {
		// tailscale status exits 1 when logged out, and still prints.
		return false
	}
	st, err := tailscale.ParseStatus([]byte(out))
	return err == nil && st.Running()
}

// serverStatus calls server.status on the socket at path.
func serverStatus(ctx context.Context, path string) (server.Status, error) {
	target, err := client.Resolve(ctx, "unix://"+path)
	if err != nil {
		return server.Status{}, err
	}
	c := client.New(target)
	defer c.Close()
	raw, err := c.Call(ctx, "server.status", nil)
	if err != nil {
		return server.Status{}, err
	}
	var st server.Status
	if err := json.Unmarshal(raw, &st); err != nil {
		return server.Status{}, rpc.Errorf(rpc.CodeUnavailable, "reading server.status: %v", err)
	}
	return st, nil
}

// serveError explains a failed tailscale command run with args, suggesting
// what to do before re-running `retry`.
//
// `tailscale serve --help` doesn't say who may change the Serve config. A
// non-root user needs to be Tailscale's operator, and some tailscaled
// versions let only root write Serve's config while it serves a Unix socket,
// so permission failures offer both the operator fix and the sudo command.
func serveError(err error, retry string, args []string) error {
	if errors.Is(err, exec.ErrNotFound) {
		return rpc.Errorf(rpc.CodeUnavailable, "tailscale isn't installed or isn't on PATH, so Tailscale Serve can't be changed; install Tailscale and run `%s` again", retry)
	}
	msg := err.Error()
	lower := strings.ToLower(msg)
	command := ShellJoin(append([]string{"tailscale"}, args...))
	if strings.Contains(lower, "must be root") {
		// Some tailscaled versions let only root write Serve's config while it
		// serves a path or Unix socket, so being its operator doesn't help.
		return rpc.Errorf(rpc.CodeRefused, "Tailscale lets only root change its Serve config while it serves a Unix socket (%s), so making this user its operator won't help. Run `sudo %s` yourself, or `atelier setup`, which changes Serve as root, then run `%s` again", msg, command, retry)
	}
	for _, s := range []string{"access denied", "unauthorized", "permission denied", "not permitted", "operator"} {
		if strings.Contains(lower, s) {
			return rpc.Errorf(rpc.CodeRefused, "Tailscale won't let this user change its Serve config (%s). Either allow this user once, as `atelier setup` does, with `sudo tailscale set --operator=$USER` and run `%s` again, or run it as root yourself: `sudo %s`", msg, retry, command)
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
