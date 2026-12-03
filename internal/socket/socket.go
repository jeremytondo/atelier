// Package socket knows where the Atelier server's Unix sockets live. It
// imports only rpc, so both the server and its clients can import it.
package socket

import (
	"os"
	"path/filepath"
	"runtime"

	"github.com/jeremytondo/atelier/internal/rpc"
)

// Environment variables that move the sockets.
const (
	// Env overrides server.sock's path. serve.sock sits next to it unless
	// ServeEnv says otherwise.
	Env = "ATELIER_SOCKET"
	// ServeEnv overrides serve.sock's path.
	ServeEnv = "ATELIER_SERVE_SOCKET"
)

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

// DefaultServePath is serve.sock's path: $ATELIER_SERVE_SOCKET if set,
// otherwise serve.sock next to server.sock at socketPath.
func DefaultServePath(socketPath string) (string, error) {
	if path := os.Getenv(ServeEnv); path != "" {
		return filepath.Abs(path)
	}
	return filepath.Join(filepath.Dir(socketPath), "serve.sock"), nil
}
