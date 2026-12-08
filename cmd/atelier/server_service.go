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
listens on the tailnet itself, at this machine's Tailscale addresses on
:8443, so the tailnet owner reaches it as atelier -H <this machine>; see
atelier server run --help.

Earlier versions had Tailscale Serve proxy :8443 to a serve.sock, and that
mapping would now hide the server's own listener, so install turns it off.
It refuses to touch a :8443 mapping that points anywhere else; turn that
off yourself with: tailscale serve --https=8443 off
:443 and :7297 are left alone. --no-serve leaves Tailscale Serve alone.

On a Mac with /Applications/Atelier.app, the app runs the server from its
own LaunchAgent, so install starts nothing and only checks Tailscale Serve.
It removes a plist an earlier install wrote, which would keep the app's
agent from loading; run atelier-mac restart afterwards.

atelier setup runs this, makes the owner Tailscale's operator, and on Linux
turns on linger, so a machine it set up needs nothing more. Elsewhere:
changing Tailscale Serve needs root or the Tailscale operator; allow this
user once with: sudo tailscale set --operator=$USER
If Tailscale still refuses, install with --no-serve and run the
tailscale serve command the error prints with sudo. A headless Linux host
also needs linger, so the server runs without a login session:
loginctl enable-linger $USER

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
				rows = append(rows, [2]string{"Removed", result.Removed + "; run atelier-mac restart so Atelier starts the server"})
			}
			rows = append(rows, [2]string{"Listens", result.Listen})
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
		Long: `Turns off Tailscale Serve's :8443 if it still points at a serve.sock, as
earlier versions set it up, stops and disables the service, and removes the unit file or plist. It only
removes what install wrote, and keeps the logs. Running it again does
nothing. --no-serve leaves Tailscale Serve alone. When Tailscale isn't
running, :8443 isn't served, so uninstall notes that and carries on.`,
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
				{"Tailnet", describeTailnet(s.Tailnet)},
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

// describeTailnet says where the server listens on the tailnet, or why it
// doesn't.
func describeTailnet(t service.TailnetStatus) string {
	switch {
	case t.Listening:
		return "listening at " + strings.Join(t.Addresses, ", ")
	case !t.OnTailnet:
		return "off the tailnet"
	case len(t.Addresses) > 0:
		return fmt.Sprintf("listening at %s only: %s", strings.Join(t.Addresses, ", "), t.Problem)
	case t.Problem != "":
		return "not listening: " + t.Problem
	}
	return "not listening"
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
