package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/service"
	"github.com/jeremytondo/atelier/internal/socket"
)

// serviceConfig describes this machine's service. Tests replace it, so no
// test ever drives the real systemctl, launchctl, journalctl or tailscale.
var serviceConfig = defaultServiceConfig

// defaultServiceConfig describes this machine's service. Only with server
// set does it resolve the binary and socket paths, which start, stop and
// logs don't need, so they work even without $XDG_RUNTIME_DIR.
func defaultServiceConfig(server bool) (service.Config, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return service.Config{}, err
	}
	cfg := service.Config{
		Platform:   service.Platform(runtime.GOOS),
		Home:       home,
		ConfigHome: os.Getenv("XDG_CONFIG_HOME"),
		UID:        os.Getuid(),
		Runner:     service.ExecRunner{},
	}
	if cfg.Platform == service.MacOS {
		cfg.AppPath = service.DefaultAppPath
	}
	if !server {
		return cfg, nil
	}
	if cfg.Binary, err = serviceBinary(); err != nil {
		return service.Config{}, err
	}
	if cfg.Socket, err = socket.DefaultPath(); err != nil {
		return service.Config{}, err
	}
	return cfg, nil
}

// serviceBinary is the atelier the service runs: the one on PATH when it's
// this very binary, as its path (a mise "latest" link, /usr/local/bin) tends
// to survive upgrades; otherwise this binary's own path.
func serviceBinary() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(self); err == nil {
		self = resolved
	}
	if onPath, err := exec.LookPath("atelier"); err == nil {
		if abs, err := filepath.Abs(onPath); err == nil {
			if resolved, err := filepath.EvalSymlinks(abs); err == nil && resolved == self {
				return abs, nil
			}
		}
	}
	return self, nil
}

// manager returns this machine's service manager, with the server's binary
// and socket paths when server is set.
func manager(server bool) (*service.Manager, error) {
	cfg, err := serviceConfig(server)
	if err != nil {
		return nil, err
	}
	return service.New(cfg)
}

func newServerInstallCmd(g *globalFlags) *cobra.Command {
	var noServe bool
	cmd := &cobra.Command{
		Use:   "install [--no-serve] [--json]",
		Short: "Run the server as a service, now and at every login",
		Long: `Installs the server as this user's service, and starts it:

  Linux  a systemd user unit, ~/.config/systemd/user/atelier.service
         ($XDG_CONFIG_HOME is honored); logs go to the journal
  macOS  a launchd LaunchAgent, ~/Library/LaunchAgents/dev.atelier.server.plist;
         logs go to ~/Library/Logs/Atelier/server.log

The service runs this atelier binary with today's socket path. The server
listens on the tailnet itself, on :8443; see atelier server run --help.
Install also turns off the Tailscale Serve :8443 rule earlier versions set
up, and refuses when :8443 serves anything else. --no-serve skips that.

On a Mac with /Applications/Atelier.app, the app runs the server from its
own LaunchAgent, so install starts nothing and only checks Tailscale Serve.
It removes a plist an earlier install wrote, which would keep the app's
agent from loading; run atelier mac restart afterwards.

atelier setup runs this, turning off the old :8443 as root, and on Linux
turns on linger, so a machine it set up needs nothing more. Elsewhere, on
Linux, tailscaled lets only root remove that rule, since it serves a Unix
socket: run atelier setup, or sudo tailscale serve --https=8443 off, and
install again. A headless Linux host also needs linger to run the server
without a login session (loginctl enable-linger $USER).

Running install again updates the service, for example after moving the
binary, and always restarts the server; atelier setup restarts it only when
the service changed.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := manager(true)
			if err != nil {
				return err
			}
			result, err := m.Install(cmd.Context(), !noServe)
			if err != nil {
				return err
			}
			if g.json {
				return printValue(cmd.OutOrStdout(), result)
			}
			rows := [][2]string{
				{"Installed", result.UnitPath},
				{"Started", fmt.Sprintf("%s (%s)", result.Unit, result.Manager)},
				{"Command", service.ShellJoin(result.Command)},
			}
			if result.AppRunsServer {
				rows = [][2]string{{"Server", "run by Atelier.app, " + result.UnitPath}}
			}
			if result.Removed != "" {
				rows = append(rows, [2]string{"Removed", result.Removed + "; run atelier mac restart so Atelier starts the server"})
			}
			switch {
			case result.ServeRemoved:
				rows = append(rows, [2]string{"Tailscale", "turned off Serve's :" + service.ServePort + ", which pointed at serve.sock"})
			case noServe:
				rows = append(rows, [2]string{"Tailscale", "Serve left alone (--no-serve)"})
			}
			for _, note := range result.Notes {
				rows = append(rows, [2]string{"Note", note})
			}
			_, err = fmt.Fprint(cmd.OutOrStdout(), columns(rows))
			return err
		},
	}
	cmd.Flags().BoolVar(&noServe, "no-serve", false, "leave Tailscale Serve alone")
	return cmd
}

func newServerUninstallCmd(g *globalFlags) *cobra.Command {
	var noServe bool
	cmd := &cobra.Command{
		Use:   "uninstall [--no-serve] [--json]",
		Short: "Stop the service and remove it",
		Long: `Stops and disables the service and removes the unit file or plist. It
only removes what install wrote, and keeps the logs; running it again does
nothing. It also turns off the Tailscale Serve :8443 rule earlier versions
set up, if it's still there; --no-serve skips that.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := manager(false)
			if err != nil {
				return err
			}
			result, err := m.Uninstall(cmd.Context(), !noServe)
			if err != nil && result.Removed == "" {
				return err
			}
			// The service is gone even if Tailscale failed: say so, then
			// report the failure.
			if g.json {
				if perr := printValue(cmd.OutOrStdout(), result); perr != nil {
					return perr
				}
				return err
			}
			removed, serve := "nothing", "left as is"
			if result.Removed != "" {
				removed = result.Removed
			}
			if result.ServeRemoved {
				serve = "turned off :" + service.ServePort
			}
			rows := [][2]string{{"Removed", removed}, {"Tailscale", serve}}
			for _, note := range result.Notes {
				rows = append(rows, [2]string{"Note", note})
			}
			if _, perr := fmt.Fprint(cmd.OutOrStdout(), columns(rows)); perr != nil {
				return perr
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&noServe, "no-serve", false, "leave Tailscale Serve alone")
	return cmd
}

// serviceAction reports a local service manager action.
type serviceAction struct {
	Unit   string `json:"unit"`
	Action string `json:"action"`
}

func newServerStartCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "start [--json]",
		Short: "Start the installed service, or the server Atelier.app runs",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := manager(false)
			if err != nil {
				return err
			}
			if err := m.Start(cmd.Context()); err != nil {
				return err
			}
			return g.reportAction(cmd, serviceAction{m.Unit(), "started"})
		},
	}
}

func newServerRestartCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "restart [--json]",
		Short: "Restart the local server through systemd or launchd, even if it cannot answer",
		Long: `Restart the local server through its service manager. This can interrupt
running operations. To restart the Mac app instead, use atelier mac restart.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := manager(false)
			if err != nil {
				return err
			}
			if err := m.Restart(cmd.Context()); err != nil {
				return err
			}
			return g.reportAction(cmd, serviceAction{m.Unit(), "restarted"})
		},
	}
}

func newServerStopCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "stop [--json]",
		Short: "Stop the installed service, or the server Atelier.app runs, until start or the next login",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := manager(false)
			if err != nil {
				return err
			}
			if err := m.Stop(cmd.Context()); err != nil {
				return err
			}
			return g.reportAction(cmd, serviceAction{m.Unit(), "stopped"})
		},
	}
}

func (g *globalFlags) reportAction(cmd *cobra.Command, a serviceAction) error {
	if g.json {
		return printValue(cmd.OutOrStdout(), a)
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s %s\n", capitalize(a.Action), a.Unit)
	return err
}

func newServerStatusCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "status [--json]",
		Short: "Show the service's state, whether server.sock answers, and where it listens on the tailnet",
		Long: `Shows whether the service is installed and running, whether server.sock
answers, and where the server listens on the tailnet, as its server.status
says: the tailnet addresses it's bound at on :8443, or why it isn't. It
exits 0 whenever it can report; read the state from the output.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := manager(true)
			if err != nil {
				return err
			}
			s, err := m.Status(cmd.Context())
			if err != nil {
				return err
			}
			if g.json {
				return printValue(cmd.OutOrStdout(), s)
			}
			installed := s.UnitPath
			switch {
			case !s.Installed:
				installed = "no"
			case s.AppRunsServer:
				installed = "by Atelier.app, " + s.UnitPath
			}
			state := s.State
			if s.Detail != "" {
				state += " (" + s.Detail + ")"
			}
			if s.StateError != "" {
				state += ": " + s.StateError
			}
			_, err = fmt.Fprint(cmd.OutOrStdout(), columns([][2]string{
				{"Service", fmt.Sprintf("%s (%s)", s.Unit, s.Manager)},
				{"Installed", installed},
				{"State", state},
				{"server.sock", describeSocket(s.ServerSocket)},
				{"Tailnet", s.Tailnet.Describe()},
			}))
			return err
		},
	}
}

func describeSocket(s service.SocketStatus) string {
	if s.Answering {
		return "answering at " + s.Path
	}
	return fmt.Sprintf("not answering at %s: %s", s.Path, s.Error)
}

func newServerLogsCmd(g *globalFlags) *cobra.Command {
	var lines int
	var follow bool
	cmd := &cobra.Command{
		Use:   "logs [-n LINES] [-f]",
		Short: "Show the service's log",
		Long: `Shows the server's log: journalctl --user -u atelier.service on Linux, and
~/Library/Logs/Atelier/server.log on macOS. The log is plain text, so
--json doesn't apply.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := g.refuseJSON(cmd, "prints the log as is"); err != nil {
				return err
			}
			m, err := manager(false)
			if err != nil {
				return err
			}
			return m.Logs(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), lines, follow)
		},
	}
	cmd.Flags().IntVarP(&lines, "lines", "n", 100, "how many of the last lines to show")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "keep showing new lines as they come")
	return cmd
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
