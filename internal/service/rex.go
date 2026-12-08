package service

import (
	"context"
	"path/filepath"
	"strconv"

	"github.com/jeremytondo/atelier/internal/rpc"
)

// On a workstation, which runs Linux, Rex's server runs as rex.service, a
// systemd user unit, and listens on a socket that the machine's Tailscale
// Serve forwards :7297 to. atelier setup writes the unit and points Serve
// at the socket, so both halves of that contract live here. A Mac is a
// desktop, which runs no Rex service: the Rex app is its server.

const (
	// RexUnitName is Rex's systemd user unit.
	RexUnitName = "rex.service"
	// RexServePort is the port Tailscale Serve exposes Rex's socket on. The
	// Rex app tries :443, which is T3 Code's, then this.
	RexServePort = "7297"
	// rexServeSocket is the socket's name, in the user's runtime directory,
	// systemd's %t.
	rexServeSocket = "rex-serve.sock"
	// rexNote heads the unit.
	rexNote = "Installed by `atelier setup`, which also points Tailscale Serve's :7297 at rex-serve.sock, for the Rex apps on other machines. Edits are replaced on the next run of setup."
)

// RexBinary is where mise installs Rex's server, through the dotfiles'
// http:rex. The latest link follows `mise upgrade`.
func RexBinary(home string) string {
	return filepath.Join(home, ".local", "share", "mise", "installs", "http-rex", "latest", "rex")
}

// rexUnit is rex.service. %h and %t are systemd's home and runtime
// directories, so the unit names no user.
var rexUnit = []byte(`# ` + rexNote + `
[Unit]
Description=Rex server
Wants=network-online.target
After=network-online.target

[Service]
ExecStart=%h/.local/share/mise/installs/http-rex/latest/rex server run --extra-listen tailnet-serve://%t/` + rexServeSocket + `
Restart=on-failure

[Install]
WantedBy=default.target
`)

// RexUnitPath is where rex.service lives, beside Atelier's unit.
func (m *Manager) RexUnitPath() string {
	return filepath.Join(filepath.Dir(m.UnitPath()), RexUnitName)
}

// RexServeSocket is the socket rex.service listens on for Tailscale Serve,
// in the user's runtime directory, which systemd names %t.
func (m *Manager) RexServeSocket() string {
	return filepath.Join("/run/user", strconv.Itoa(m.UID), rexServeSocket)
}

// RexController drives rex.service.
func (m *Manager) RexController() Controller {
	return Systemd{Unit: RexUnitName, Path: m.RexUnitPath(), Runner: m.Runner}
}

// InstallRex writes rex.service and runs it, now and at every login. It
// reports whether the unit changed. An unchanged one is only enabled and
// started, never restarted, since a restart starts the programs in Rex's
// sessions over. A changed one, such as the unit the dotfiles used to
// track, is replaced and restarted. Only Linux runs it.
func (m *Manager) InstallRex(ctx context.Context) (bool, error) {
	if m.Platform != Linux {
		return false, rpc.Errorf(rpc.CodeNotSupported, "Rex's service runs on Linux only, not on %q; a Mac's Rex.app runs its own server", m.Platform)
	}
	return ensure(ctx, m.RexController(), m.RexUnitPath(), rexUnit)
}
