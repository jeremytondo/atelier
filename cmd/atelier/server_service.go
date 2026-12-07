package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/rpc"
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
		Path:       os.Getenv("PATH"),
		Runner:     service.ExecRunner{},
	}
	if self, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(self); err == nil {
			cfg.Executable = resolved
		}
	}
	if cfg.Platform == service.MacOS {
		cfg.Applications = []string{"/Applications", filepath.Join(home, "Applications")}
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
	if cfg.ServeSocket, err = socket.DefaultServePath(cfg.Socket); err != nil {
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
		Short: "Run the server as a service, now and at every login, and put it on the tailnet",
		Long: `Installs the server as this user's service, and starts it:

  Linux  a systemd user unit, ~/.config/systemd/user/atelier.service
         ($XDG_CONFIG_HOME is honored); logs go to the journal
  macOS  a launchd LaunchAgent, ~/Library/LaunchAgents/dev.atelier.server.plist;
         logs go to ~/Library/Logs/Atelier/server.log

The service runs this atelier binary with today's socket paths. Then
Tailscale Serve proxies HTTPS on :8443 to serve.sock, so the tailnet owner
reaches it as atelier -H <this machine>. :443 and :7297 are left alone.
--no-serve skips Tailscale, for a machine that stays off the tailnet.

On a Mac with Atelier.app, the app runs the server from inside itself, with
its own LaunchAgent, so install writes no plist and starts nothing: it only
points Tailscale Serve at serve.sock, a step the app leaves to you because
Tailscale may need your permission for it. It says so when an agent an
earlier install wrote is still there, competing with the app's; remove that
with atelier server uninstall --no-serve.

Changing Tailscale Serve needs root or the Tailscale operator; allow this
user once with: sudo tailscale set --operator=$USER
If Tailscale still refuses, install with --no-serve and run the
tailscale serve command the error prints with sudo.

A headless Linux host also needs linger, so the server runs without a login
session: loginctl enable-linger $USER

Running install again updates the service, for example after moving the
binary.`,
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
			serve := "skipped (--no-serve)"
			if result.Serve != nil {
				serve = fmt.Sprintf("https :%s -> %s", result.Serve.HTTPSPort, result.Serve.Target)
			}
			rows := [][2]string{
				{"Installed", result.UnitPath},
				{"Started", fmt.Sprintf("%s (%s)", result.Unit, result.Manager)},
				{"Command", service.ShellJoin(result.Command)},
			}
			if result.AppAgent != "" {
				rows = [][2]string{{"Server", "run by Atelier.app's agent, " + result.AppAgent}}
			}
			rows = append(rows, [2]string{"Tailscale", serve})
			for _, note := range result.Notes {
				rows = append(rows, [2]string{"Note", note})
			}
			_, err = fmt.Fprint(cmd.OutOrStdout(), columns(rows))
			return err
		},
	}
	cmd.Flags().BoolVar(&noServe, "no-serve", false, "don't configure Tailscale Serve")
	return cmd
}

func newServerUninstallCmd(g *globalFlags) *cobra.Command {
	var noServe bool
	cmd := &cobra.Command{
		Use:   "uninstall [--no-serve] [--json]",
		Short: "Stop the service, remove it, and take it off the tailnet",
		Long: `Turns off Tailscale Serve's :8443 if it points at this server's serve.sock,
stops and disables the service, and removes the unit file or plist. It only
removes what install wrote, and keeps the logs. Running it again does
nothing. --no-serve leaves Tailscale Serve alone. When Tailscale isn't
running, :8443 isn't served, so uninstall notes that and carries on.

On a Mac with Atelier.app, the app's own agent is left alone: uninstall
removes only a plist an earlier install wrote, stopping it only if launchd
runs that one. Reopen Atelier afterwards so it starts its server.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := manager(!noServe)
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

// serviceAction is start's and stop's result.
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
		Short: "Show the service's state, whether its sockets answer, and its Tailscale Serve mapping",
		Long: `Shows whether the service is installed and running, whether server.sock and
serve.sock answer server.ping (serve.sock refuses local callers, which still
counts as answering), and what Tailscale Serve's :8443 points at. It exits 0
whenever it can report; read the state from the output.

On a Mac with Atelier.app, the service is the app's agent, and a plist an
earlier install wrote, which competes with it, is reported as a conflict.`,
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
			case s.AppAgent != "":
				installed = "by Atelier.app, " + s.AppAgent
			}
			state := s.State
			if s.Detail != "" {
				state += " (" + s.Detail + ")"
			}
			if s.LoadedFrom != "" && s.LoadedFrom != s.UnitPath {
				state += ", loaded from " + s.LoadedFrom
			}
			if s.StateError != "" {
				state += ": " + s.StateError
			}
			serve := "not serving :" + s.TailscaleServe.HTTPSPort
			switch {
			case s.TailscaleServe.Error != "":
				serve = "unknown: " + s.TailscaleServe.Error
			case s.TailscaleServe.Configured:
				serve = fmt.Sprintf("https :%s -> %s", s.TailscaleServe.HTTPSPort, s.TailscaleServe.Target)
			case s.TailscaleServe.Target != "":
				serve = fmt.Sprintf("https :%s -> %s (not this server's serve.sock)", s.TailscaleServe.HTTPSPort, s.TailscaleServe.Target)
			}
			rows := [][2]string{
				{"Service", fmt.Sprintf("%s (%s)", s.Unit, s.Manager)},
				{"Installed", installed},
				{"State", state},
				{"server.sock", describeSocket(s.ServerSocket)},
				{"serve.sock", describeSocket(s.ServeSocket)},
				{"Tailscale", serve},
			}
			if s.Conflict != "" {
				rows = append(rows, [2]string{"Conflict", s.Conflict})
			}
			_, err = fmt.Fprint(cmd.OutOrStdout(), columns(rows))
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
			if g.json {
				return rpc.NewError(rpc.CodeBadRequest, "atelier server logs prints the log as is; --json doesn't apply")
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
