package service

import (
	"context"
	"os"
	"path/filepath"
	"strconv"

	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
)

// On a workstation, Rex's server runs as a user service, and listens on a
// socket that the machine's Tailscale Serve forwards :7297 to: on Linux,
// rex.service, a systemd user unit; on a headless Mac, a LaunchAgent
// labeled dev.atelier.rex. atelier setup writes the service and points
// Serve at the socket, so both halves of that contract live here. A desktop
// Mac runs no Rex service: the Rex app is its server.

const (
	// RexUnitName is Rex's systemd user unit.
	RexUnitName = "rex.service"
	// RexLabel is the label of Rex's LaunchAgent. Rex sets up no launchd
	// service of its own (`rex server install` is for Linux and Windows),
	// so it's labeled beside Atelier's own, dev.atelier.server.
	RexLabel = "dev.atelier.rex"
	// RexServePort is the port Tailscale Serve exposes Rex's socket on. The
	// Rex app tries :443, which is T3 Code's, then this.
	RexServePort = "7297"
	// rexServeSocket is the socket's name, in the user's runtime directory
	// on Linux, systemd's %t.
	rexServeSocket = "rex-serve.sock"
	// rexNote heads the service's definition.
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

// RexUnit is Rex's service's name in this platform's manager: its systemd
// unit or launchd label.
func (m *Manager) RexUnit() string {
	if m.Platform == MacOS {
		return RexLabel
	}
	return RexUnitName
}

// RexUnitPath is where Rex's service's definition lives, beside Atelier's.
func (m *Manager) RexUnitPath() string {
	if m.Platform == MacOS {
		return filepath.Join(m.Home, "Library", "LaunchAgents", RexLabel+".plist")
	}
	return filepath.Join(filepath.Dir(m.UnitPath()), RexUnitName)
}

// RexLogPath is where launchd writes Rex's server's output on macOS, beside
// Atelier's. On Linux the journal keeps it.
func (m *Manager) RexLogPath() string {
	return filepath.Join(m.Home, "Library", "Logs", "Atelier", "rex.log")
}

// RexServeSocket is the socket Rex's service listens on for Tailscale
// Serve. On Linux it's in the user's runtime directory, which systemd names
// %t. A Mac has no runtime directory, so it's in setup's state directory,
// ~/.local/state/atelier: it stays put, unlike $TMPDIR, whose files macOS
// cleans away once they go unused for days; it's short enough for a
// socket's 104-byte path; and it has no space, which a tailnet-serve:// URL
// can't hold, as ~/Library/Application Support, where Atelier's own sockets
// are, does.
func (m *Manager) RexServeSocket() string {
	if m.Platform == MacOS {
		return filepath.Join(m.Home, ".local", "state", "atelier", rexServeSocket)
	}
	return filepath.Join("/run/user", strconv.Itoa(m.UID), rexServeSocket)
}

// RexController drives Rex's service in this platform's manager.
func (m *Manager) RexController() Controller {
	if m.Platform == MacOS {
		return Launchd{Label: RexLabel, Path: m.RexUnitPath(), LogPath: m.RexLogPath(), UID: m.UID, Runner: m.Runner}
	}
	return Systemd{Unit: RexUnitName, Path: m.RexUnitPath(), Runner: m.Runner}
}

// rexDefinition is Rex's service's definition on this platform.
func (m *Manager) rexDefinition() ([]byte, error) {
	switch m.Platform {
	case Linux:
		return rexUnit, nil
	case MacOS:
		args := []string{RexBinary(m.Home), "server", "run", "--extra-listen", "tailnet-serve://" + m.RexServeSocket()}
		return renderPlist(rexNote, RexLabel, launchdPath(m.Home), m.RexLogPath(), args)
	}
	return nil, unsupported(m.Platform)
}

// InstallRex writes Rex's service and runs it, now and at every login. It
// reports whether the definition changed. An unchanged one is only enabled
// and started, never restarted, since a restart starts the programs in
// Rex's sessions over. A changed one, such as the unit the dotfiles used to
// track, is replaced and restarted.
func (m *Manager) InstallRex(ctx context.Context) (bool, error) {
	definition, err := m.rexDefinition()
	if err != nil {
		return false, err
	}
	if m.Platform == MacOS {
		// Rex makes the socket, but not its directory.
		if err := os.MkdirAll(filepath.Dir(m.RexServeSocket()), 0o755); err != nil {
			return false, err
		}
	}
	return ensure(ctx, m.RexController(), m.RexUnitPath(), definition)
}

// RemoveRex removes Rex's service from a Mac that's now a desktop, where
// Rex.app is the server, and, if serve is set, turns off Tailscale Serve's
// :7297 when it points at the service's socket. It reports whether it
// removed anything.
func (m *Manager) RemoveRex(ctx context.Context, serve bool) (bool, error) {
	removed := false
	if _, err := os.Stat(m.RexUnitPath()); err == nil {
		if err := m.RexController().Uninstall(ctx); err != nil {
			return false, err
		}
		removed = true
	}
	if !serve {
		return removed, nil
	}
	s, err := m.serveStatus(ctx, RexServePort, m.RexServeSocket())
	if err != nil || !s.Configured {
		return removed, err
	}
	if _, err := m.Runner.Output(ctx, "tailscale", tailscale.ServeOffArgs(RexServePort)...); err != nil {
		return removed, serveError(err, "atelier setup", tailscale.ServeOffArgs(RexServePort))
	}
	return true, nil
}
