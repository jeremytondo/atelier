package server

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
)

// Environment variables that move the sockets.
const (
	// SocketEnv overrides server.sock's path. serve.sock sits next to it
	// unless ServeSocketEnv says otherwise.
	SocketEnv = "ATELIER_SOCKET"
	// ServeSocketEnv overrides serve.sock's path.
	ServeSocketEnv = "ATELIER_SERVE_SOCKET"
)

// DefaultSocketPath is server.sock's path: $ATELIER_SOCKET if set, otherwise
// $XDG_RUNTIME_DIR/atelier/server.sock on Linux and
// ~/Library/Application Support/Atelier/server.sock on macOS.
func DefaultSocketPath() (string, error) {
	if path := os.Getenv(SocketEnv); path != "" {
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
		return "", fmt.Errorf("XDG_RUNTIME_DIR isn't set; set %s to the socket's path", SocketEnv)
	}
	return filepath.Join(runtimeDir, "atelier", "server.sock"), nil
}

// DefaultServeSocketPath is serve.sock's path: $ATELIER_SERVE_SOCKET if set,
// otherwise serve.sock next to server.sock at socketPath.
func DefaultServeSocketPath(socketPath string) (string, error) {
	if path := os.Getenv(ServeSocketEnv); path != "" {
		return filepath.Abs(path)
	}
	return filepath.Join(filepath.Dir(socketPath), "serve.sock"), nil
}

// listenUnix listens on a Unix socket at path that only its owner can
// connect to, and replaces a stale socket nothing listens on. It creates the
// socket's directory if it's missing and makes it private to the server's
// user, unless it's a shared directory with the sticky bit, such as /tmp,
// where the socket's own mode protects it.
//
// The socket is created under a restrictive umask, so it's never open to
// others, even briefly. The umask is process-wide, so listenUnix must run
// before anything else creates files: Start runs it at startup, before the
// server does anything else.
func listenUnix(path string) (*net.UnixListener, error) {
	if err := privateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	if err := removeStale(path); err != nil {
		return nil, err
	}
	// Connecting needs write permission on the socket, which 0600 gives
	// only its owner.
	umask := syscall.Umask(0o177)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	syscall.Umask(umask)
	return ln, err
}

// privateDir creates dir 0700 if it's missing and refuses one another user
// owns. It never changes an existing directory's mode (ATELIER_SOCKET may
// point anywhere, even $HOME); the socket's own 0600 mode protects it, and
// a sticky directory such as /tmp is accepted as is.
func privateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSticky != 0 {
		return nil
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("%s belongs to another user; the server's sockets need a directory of their own", dir)
	}
	return nil
}

// removeStale removes a socket left at path by a server that didn't shut
// down cleanly. It refuses to remove anything but a socket, or a socket a
// server still listens on.
func removeStale(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode().Type() != fs.ModeSocket {
		return fmt.Errorf("%s exists and isn't a socket", path)
	}
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err == nil {
		conn.Close()
		return fmt.Errorf("another server is already listening on %s", path)
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("checking %s: %w", path, err)
	}
	return os.Remove(path)
}
