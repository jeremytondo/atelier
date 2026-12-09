package main

import (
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
	"github.com/jeremytondo/atelier/internal/miseapi"
	"github.com/jeremytondo/atelier/internal/osapi"
	"github.com/jeremytondo/atelier/internal/rexapi"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/service"
	"github.com/jeremytondo/atelier/internal/serviceapi"
	"github.com/jeremytondo/atelier/internal/socket"
	"github.com/jeremytondo/atelier/internal/t3api"
)

func newServerCmd(g *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "server",
		Short: "Run the Atelier server, which serves the API on this machine, or manage its service",
		RunE:  group,
		// The server and its service are always this machine's.
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			if g.host != "" {
				return g.fail(cmd, rpc.Errorf(rpc.CodeBadRequest, "%s works on this machine only; -H/--host doesn't apply", cmd.CommandPath()))
			}
			return nil
		},
	}
	cmd.AddCommand(
		newServerRunCmd(),
		newServerInstallCmd(g),
		newServerUninstallCmd(g),
		newServerStartCmd(g),
		newServerStopCmd(g),
		newServerStatusCmd(g),
		newServerLogsCmd(g),
	)
	return cmd
}

func newServerRunCmd() *cobra.Command {
	var socketPath, serveSocket string
	var followFleet, toLog bool
	cmd := &cobra.Command{
		Use:   "run [--socket PATH] [--fleet=false] [--log]",
		Short: "Run the server in the foreground until interrupted",
		Long: `Serves the API on two listeners that never share a trust boundary:

  server.sock     a Unix socket for local processes running as this user
  tailnet://:8443 plain HTTP at this machine's tailnet addresses, admitting
                  only the tailnet owner's other machines

server.sock defaults to $XDG_RUNTIME_DIR/atelier/server.sock on Linux and
~/Library/Application Support/Atelier/server.sock on macOS, or $ATELIER_SOCKET.

The tailnet listener binds :8443 at each of this machine's Tailscale
addresses, never at a wildcard, and follows them: it binds once Tailscale
comes up, and moves when the addresses change. WireGuard encrypts the
traffic, so it's plain HTTP. Each connection's caller is found with
tailscale whois, and admitted only when it's another machine of the
tailnet's owner: this machine itself, tagged machines, machines shared in,
and other users' machines are refused, as are requests from web pages or
naming another host. A Tailscale Serve rule on :8443 would hide it.

It also follows the tailnet's other Atelier servers for fleet.*: the online
Linux and macOS machines this machine's tailnet owner owns, found with
tailscale status every 30 seconds. --fleet=false turns that off.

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
			srv, err := server.New(server.Config{
				SocketPath: socketPath,
				HostIDPath: hostID,
				Probes:     host.DefaultProbes(),
				Logger:     logger,
			})
			if err != nil {
				return err
			}
			registerServerAPIs(srv, followFleet)
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			return srv.Run(ctx)
		},
	}
	cmd.Flags().StringVar(&socketPath, "socket", "", "server.sock's `path`")
	// Services installed before the tailnet listener pass --serve-socket;
	// it's ignored, so they still start until setup rewrites them.
	cmd.Flags().StringVar(&serveSocket, "serve-socket", "", "ignored: the server listens on the tailnet itself")
	_ = cmd.Flags().MarkHidden("serve-socket")
	cmd.Flags().BoolVar(&followFleet, "fleet", true, "follow the tailnet's other Atelier servers for fleet.*")
	cmd.Flags().BoolVar(&toLog, "log", false, "append the server's output to the service's log rather than stderr")
	return cmd
}

// registerServerAPIs registers every built-in API namespace on srv. Both
// `atelier server run` and the surface generator call this, so a new namespace
// can't be wired into the server without appearing in docs/surface.md.
func registerServerAPIs(srv *server.Server, followFleet bool) {
	osapi.Register(srv, osapi.Config{})
	miseapi.Register(srv, miseapi.Config{})
	serviceapi.Register(srv, serviceapi.Config{})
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
