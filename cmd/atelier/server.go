package main

import (
	"log/slog"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/host"
	"github.com/jeremytondo/atelier/internal/osapi"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/socket"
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
	cmd := &cobra.Command{
		Use:   "run [--socket PATH] [--serve-socket PATH]",
		Short: "Run the server in the foreground until interrupted",
		Long: `Serves the API on two Unix sockets that never share a trust boundary:

  server.sock  for local processes running as this user
  serve.sock   for Tailscale Serve, admitting only this machine's tailnet owner

server.sock defaults to $XDG_RUNTIME_DIR/atelier/server.sock on Linux and
~/Library/Application Support/Atelier/server.sock on macOS, or $ATELIER_SOCKET.
serve.sock sits next to it, unless $ATELIER_SERVE_SOCKET says otherwise.

SIGINT or SIGTERM shuts the server down and removes its sockets.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var err error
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
			srv, err := server.New(server.Config{
				SocketPath:      socketPath,
				ServeSocketPath: serveSocket,
				HostIDPath:      hostID,
				Probes:          host.DefaultProbes(),
				Logger:          slog.New(slog.NewTextHandler(cmd.ErrOrStderr(), nil)),
			})
			if err != nil {
				return err
			}
			osapi.Register(srv, osapi.Config{})
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			return srv.Run(ctx)
		},
	}
	cmd.Flags().StringVar(&socketPath, "socket", "", "server.sock's `path`")
	cmd.Flags().StringVar(&serveSocket, "serve-socket", "", "serve.sock's `path`")
	return cmd
}
