package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"

	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/rpc"
)

// On a workstation, which runs Linux, Rex's server runs as rex.service, a
// systemd user unit, and listens on a socket that the machine's Tailscale
// Serve forwards :7297 to. atelier setup writes the unit and points Serve
// at the socket, so both halves of that contract live here. A Mac is a
// desktop, which runs no Rex service: the Rex app is its server. A Mac an
// earlier setup made a workstation ran one, which RemoveOldRex takes away.

const (
	// RexUnitName is Rex's systemd user unit.
	RexUnitName = "rex.service"
	// RexServePort is the port Tailscale Serve exposes Rex's socket on. The
	// Rex app tries :443, which is T3 Code's, then this.
	RexServePort = "7297"
	// rexServeSocket is the socket's name, in the user's runtime directory,
	// systemd's %t.
	rexServeSocket = "rex-serve.sock"
	// oldRexLabel is the LaunchAgent an earlier atelier setup ran Rex's
	// server from on a Mac it set up as a workstation.
	oldRexLabel = "dev.atelier.rex"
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

// oldRexPlist is the LaunchAgent an earlier setup wrote on a Mac it set up
// as a workstation.
func (m *Manager) oldRexPlist() string {
	return filepath.Join(m.Home, "Library", "LaunchAgents", oldRexLabel+".plist")
}

// RemoveOldRex takes away the Rex service an earlier setup ran on a Mac it
// made a workstation, now that a Mac is a desktop, whose Rex.app is the
// server: it boots out and deletes ~/Library/LaunchAgents/dev.atelier.rex.plist,
// and, if serve is set, turns off Tailscale Serve's :7297 when it points at
// a Rex socket, which a sandboxed Tailscale.app can't reach. It reports
// whether it removed anything, and in note why it couldn't look at :7297.
// Off a Mac it does nothing.
func (m *Manager) RemoveOldRex(ctx context.Context, serve bool) (removed bool, note string, err error) {
	if m.Platform != MacOS {
		return false, "", nil
	}
	if _, err := os.Stat(m.oldRexPlist()); err == nil {
		agent := Launchd{Label: oldRexLabel, Path: m.oldRexPlist(), UID: m.UID, Runner: m.Runner}
		if err := agent.Uninstall(ctx); err != nil {
			return false, "", err
		}
		removed = true
	}
	if !serve {
		return removed, "", nil
	}
	s, err := m.serveStatus(ctx, RexServePort, "")
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return removed, "", nil
	case err != nil && tailscaleDown(err):
		return removed, fmt.Sprintf("Tailscale isn't running or logged in (%v), so Tailscale Serve's :%s can't be checked; once it is, run `atelier setup` again to turn off one that points at rex-serve.sock", err, RexServePort), nil
	case err != nil:
		return removed, "", serveError(err, "atelier setup", tailscale.ServeStatusArgs())
	case !socketNamed(s.Target, rexServeSocket):
		return removed, "", nil
	}
	if err := m.tailscaleServe(ctx, "atelier setup", tailscale.ServeOffArgs(RexServePort)); err != nil {
		return removed, "", err
	}
	return true, "", nil
}
