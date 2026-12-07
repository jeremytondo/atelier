package service

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
)

// On a Linux workstation, Rex's server runs as rex.service, a systemd user
// unit, and listens on a socket that the machine's Tailscale Serve forwards
// :7297 to. atelier setup writes the unit and points Serve at the socket, so
// both halves of that contract live here. A Mac runs no Rex service: on a
// desktop Mac the Rex app is the server, and a headless Mac doesn't run one
// yet.

const (
	// RexUnitName is Rex's systemd user unit.
	RexUnitName = "rex.service"
	// RexServePort is the port Tailscale Serve exposes Rex's socket on. The
	// Rex app tries :443, which is T3 Code's, then this.
	RexServePort = "7297"
	// rexServeSocket is the socket's name in the user's runtime directory,
	// systemd's %t.
	rexServeSocket = "rex-serve.sock"
)

// RexBinary is where mise installs Rex's server, through the dotfiles'
// http:rex. The latest link follows `mise upgrade`.
func RexBinary(home string) string {
	return filepath.Join(home, ".local", "share", "mise", "installs", "http-rex", "latest", "rex")
}

// rexUnit is rex.service. %h and %t are systemd's home and runtime
// directories, so the unit names no user.
var rexUnit = []byte(`# Installed by ` + "`atelier setup`" + `, which also points Tailscale Serve's :7297 at
# rex-serve.sock, for the Rex apps on other machines. Edits are replaced on
# the next run of setup.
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

// RexUnitPath is where rex.service lives, beside atelier.service.
func (m *Manager) RexUnitPath() string {
	return filepath.Join(filepath.Dir(m.UnitPath()), RexUnitName)
}

// RexServeSocket is the socket rex.service listens on for Tailscale Serve:
// the user's runtime directory's, which systemd names %t.
func (m *Manager) RexServeSocket() string {
	return filepath.Join("/run/user", strconv.Itoa(m.UID), rexServeSocket)
}

// InstallRex writes rex.service and runs it, now and at every login. It
// reports whether the unit changed. An unchanged unit is only enabled and
// started, never restarted, since a restart starts the programs in Rex's
// sessions over. A changed one, such as the unit the dotfiles used to track,
// is replaced and restarted.
func (m *Manager) InstallRex(ctx context.Context) (bool, error) {
	if m.Platform != Linux {
		return false, unsupported(m.Platform)
	}
	unit := Systemd{Unit: RexUnitName, Path: m.RexUnitPath(), Runner: m.Runner}
	current, err := os.ReadFile(unit.Path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if bytes.Equal(current, rexUnit) {
		return false, unit.systemctl(ctx, "enable", "--now", RexUnitName)
	}
	return true, unit.Install(ctx, rexUnit)
}
