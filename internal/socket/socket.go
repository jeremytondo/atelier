// Package socket knows where the Atelier server listens: server.sock, its
// Unix socket for local processes, and TailnetPort, the port it listens on
// at the machine's tailnet addresses. It imports only rpc, so both the
// server and its clients can import it.
package socket

import (
	"os"
	"path/filepath"
	"runtime"

	"github.com/jeremytondo/atelier/internal/rpc"
)

// Env overrides server.sock's path.
const Env = "ATELIER_SOCKET"

// TailnetPort is the port the server listens on at each of the machine's
// tailnet addresses, in plain HTTP: WireGuard encrypts the tailnet's
// traffic and authenticates its machines.
const TailnetPort = "8443"

// DefaultPath is server.sock's path: $ATELIER_SOCKET if set, otherwise
// $XDG_RUNTIME_DIR/atelier/server.sock on Linux and
// ~/Library/Application Support/Atelier/server.sock on macOS.
func DefaultPath() (string, error) {
	if path := os.Getenv(Env); path != "" {
		return filepath.Abs(path)
	}
	if runtime.GOOS == "darwin" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, "Library", "Application Support", "Atelier", "server.sock"), nil
	}
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if !filepath.IsAbs(runtimeDir) {
		return "", rpc.Errorf(rpc.CodeUnavailable, "XDG_RUNTIME_DIR isn't set, so the local server's socket can't be found; set XDG_RUNTIME_DIR, or %s to the socket's path", Env)
	}
	return filepath.Join(runtimeDir, "atelier", "server.sock"), nil
}
