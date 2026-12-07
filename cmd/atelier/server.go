package main

import (
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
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
	var socketPath, serveSocket, logFile string
	var followFleet bool
	cmd := &cobra.Command{
		Use:   "run [--socket PATH] [--serve-socket PATH] [--fleet=false] [--log FILE]",
		Short: "Run the server in the foreground until interrupted",
		Long: `Serves the API on two Unix sockets that never share a trust boundary:

  server.sock  for local processes running as this user
  serve.sock   for Tailscale Serve, admitting only this machine's tailnet owner

server.sock defaults to $XDG_RUNTIME_DIR/atelier/server.sock on Linux and
~/Library/Application Support/Atelier/server.sock on macOS, or $ATELIER_SOCKET.
serve.sock sits next to it, unless $ATELIER_SERVE_SOCKET says otherwise.

It also follows the tailnet's other Atelier servers for fleet.*: the online
Linux and macOS machines this machine's tailnet owner owns, found with
tailscale status every 30 seconds. --fleet=false turns that off.

--log appends everything the server writes to FILE rather than to stderr;
a leading ~/ in FILE is the home directory. It's for Atelier.app's
LaunchAgent, which can't name the user's home in its plist.

SIGINT or SIGTERM shuts the server down and removes its sockets.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var err error
			output := cmd.ErrOrStderr()
			if logFile != "" {
				log, err := appendToLog(logFile)
				if err != nil {
					return err
				}
				defer log.Close()
				output = log
			}
			if socketPath == "" {
				if socketPath, err = socket.DefaultPath(); err != nil {
					return err
				}
			}
			if serveSocket == "" {
				if serveSocket, err = socket.DefaultServePath(socketPath); err != nil {
					return err
				}
			}
			hostID, err := host.DefaultIDPath()
			if err != nil {
				return err
			}
			logger := slog.New(slog.NewTextHandler(output, nil))
			srv, err := server.New(server.Config{
				SocketPath:      socketPath,
				ServeSocketPath: serveSocket,
				HostIDPath:      hostID,
				Probes:          host.DefaultProbes(),
				Logger:          logger,
			})
			if err != nil {
				return err
			}
			osapi.Register(srv, osapi.Config{})
			miseapi.Register(srv, miseapi.Config{})
			serviceapi.Register(srv, serviceapi.Config{})
			rexapi.Register(srv, rexapi.Config{})
			t3api.Register(srv, t3api.Config{})
			if followFleet {
				fleet.Register(srv, fleet.Config{})
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			return srv.Run(ctx)
		},
	}
	cmd.Flags().StringVar(&socketPath, "socket", "", "server.sock's `path`")
	cmd.Flags().StringVar(&serveSocket, "serve-socket", "", "serve.sock's `path`")
	cmd.Flags().BoolVar(&followFleet, "fleet", true, "follow the tailnet's other Atelier servers for fleet.*")
	cmd.Flags().StringVar(&logFile, "log", "", "append the server's output to `FILE` rather than stderr")
	return cmd
}

// appendToLog opens the log at path for appending, creating it and its
// folder, and makes it this process's stdout and stderr, so a panic, which
// the runtime writes to the descriptor itself, lands there too. A leading ~/
// is the home directory: launchd passes arguments as they are, and a plist
// inside an app can't know whose home it runs in.
func appendToLog(path string) (*os.File, error) {
	path, err := expandHome(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	log, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	for _, fd := range []int{1, 2} {
		if err := unix.Dup2(int(log.Fd()), fd); err != nil {
			log.Close()
			return nil, fmt.Errorf("sending output to %s: %w", path, err)
		}
	}
	return log, nil
}

// expandHome replaces a leading ~/ in path with the home directory, and
// requires the result to be absolute.
func expandHome(path string) (string, error) {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, rest)
	}
	if !filepath.IsAbs(path) {
		return "", rpc.Errorf(rpc.CodeBadRequest, "--log needs an absolute path, or one starting with ~/, not %q", path)
	}
	return path, nil
}
