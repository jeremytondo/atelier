package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/host"
	"github.com/jeremytondo/atelier/internal/macapp"
	"github.com/jeremytondo/atelier/internal/mactest"
	"github.com/jeremytondo/atelier/internal/miseapi"
	"github.com/jeremytondo/atelier/internal/osapi"
	"github.com/jeremytondo/atelier/internal/rexapi"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/service"
	"github.com/jeremytondo/atelier/internal/serviceapi"
	"github.com/jeremytondo/atelier/internal/socket"
	"github.com/jeremytondo/atelier/internal/t3api"
	"github.com/jeremytondo/atelier/internal/vm"
)

func newServerCmd(g *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "server",
		Short: "Run the Atelier server, which serves the API on this machine, or manage its service",
		RunE:  g.group,
	}
	cmd.AddCommand(
		newServerRunCmd(),
		newServerInstallCmd(g),
		newServerUninstallCmd(g),
		newServerStartCmd(g),
		newServerStopCmd(g),
		newServerRestartCmd(g),
		newServerStatusCmd(g),
		newServerLogsCmd(g),
	)
	return cmd
}

func newServerRunCmd() *cobra.Command {
	var socketPath string
	var followFleet, localOnly, toLog bool
	cmd := &cobra.Command{
		Use:   "run [--socket PATH] [--local-only] [--fleet=false] [--log] [--json]",
		Short: "Run the server in the foreground until interrupted",
		Long: `By default serves the API on two listeners that never share a trust boundary:

  server.sock     a Unix socket for local processes running as this user
  tailnet://:8443 plain HTTP at this machine's tailnet addresses, admitting
                  personal peers and explicitly granted identities

server.sock defaults to $XDG_RUNTIME_DIR/atelier/server.sock on Linux and
~/Library/Application Support/Atelier/server.sock on macOS, or $ATELIER_SOCKET.

The tailnet listener binds :8443 at each of this machine's Tailscale
addresses, never at a wildcard, and follows them: it binds once Tailscale
comes up, and moves when the addresses change. WireGuard encrypts the
traffic, so it's plain HTTP. Each connection's caller is found with
tailscale whois. Personal peers are admitted by owner. To manage a tagged
VM or grant only mac.notify, configure ~/.config/atelier/fleet.json on each
receiver (README.md#restricted-development-vm). Grants require stable Tailscale node IDs.
Shared machines, web pages and calls naming another host are refused. A Tailscale Serve rule on :8443 would hide it.

It follows source events from other Atelier servers to maintain host.list for known
Linux and macOS machines this machine's tailnet owner owns, found with
tailscale status every 30 seconds. --fleet=false turns that off.
--local-only disables both the tailnet listener and fleet discovery. Use it
with a private socket for development.

--log appends everything the server writes to the service's log,
~/Library/Logs/Atelier/server.log, rather than to stderr. Atelier.app's
LaunchAgent runs it so, since a plist inside an app can't name the home
directory. When the log can't be opened, it says so and keeps to stderr.

SIGINT or SIGTERM shuts the server down and removes server.sock.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var err error
			if toLog {
				logToService(cmd.ErrOrStderr())
			}
			if socketPath == "" {
				if socketPath, err = socket.DefaultPath(); err != nil {
					return err
				}
			}
			hostID, err := host.DefaultIDPath()
			if err != nil {
				return err
			}
			logger := slog.New(slog.NewTextHandler(cmd.ErrOrStderr(), nil))
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			srv, err := server.New(server.Config{
				FleetPolicyPath: filepath.Join(home, ".config", "atelier", "fleet.json"),
				SocketPath:      socketPath,
				LocalOnly:       localOnly,
				HostIDPath:      hostID,
				Probes:          host.DefaultProbes(),
				Logger:          logger,
			})
			if err != nil {
				return err
			}
			registerServerAPIs(srv, followFleet && !localOnly)
			// Refresh only after this build starts serving. Private development
			// servers must leave the installed build's skills alone.
			if !localOnly {
				srv.Go(func(context.Context) { refreshInstalledSkills(logger) })
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			return srv.Run(ctx)
		},
	}
	cmd.Flags().StringVar(&socketPath, "socket", "", "server.sock's `path`")
	cmd.Flags().BoolVar(&localOnly, "local-only", false, "serve only the Unix socket and disable fleet discovery")
	cmd.Flags().BoolVar(&followFleet, "fleet", true, "maintain host.list from other servers on the tailnet")
	cmd.Flags().BoolVar(&toLog, "log", false, "append the server's output to the service's log rather than stderr")
	return cmd
}

// registerServerAPIs registers every built-in API namespace on srv. Both
// `atelier server run` and TestSurfaceInvariants call this, so every wired
// namespace is checked by the surface invariant tests.
func registerServerAPIs(srv *server.Server, followFleet bool) {
	helper := macapp.Local()
	osapi.Register(srv, osapi.Config{})
	miseapi.Register(srv, miseapi.Config{})
	mactest.Register(srv)
	vm.Register(srv)
	serviceapi.Register(srv, serviceapi.Config{MacReport: helper.Report})
	rexapi.Register(srv, rexapi.Config{})
	t3api.Register(srv, t3api.Config{})
	if followFleet {
		fleet.Register(srv, fleet.Config{})
	}
}

// logToService sends this process's output to the service's log. When it
// can't, it says so on stderr and leaves the output there: under launchd,
// failing would only have the server restarted, unseen, again and again.
func logToService(stderr io.Writer) {
	cfg, err := serviceConfig(false)
	if err == nil {
		var m *service.Manager
		if m, err = service.New(cfg); err == nil {
			err = appendOutputTo(m.LogPath())
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "atelier: logging to stderr, not the service's log: %v\n", err)
	}
}

// appendOutputTo makes the file at path, appended to, this process's stdout
// and stderr, so the logger, and a panic, which the runtime writes to the
// descriptor itself, land there.
func appendOutputTo(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	log, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	defer log.Close()
	for _, fd := range []int{1, 2} {
		if err := unix.Dup2(int(log.Fd()), fd); err != nil {
			return fmt.Errorf("sending output to %s: %w", path, err)
		}
	}
	return nil
}
