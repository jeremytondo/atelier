package service

import (
	"context"
	"os"
	"path/filepath"

	"github.com/jeremytondo/atelier/internal/rpc"
)

// On a Mac with Atelier.app, the app runs the server from a LaunchAgent it
// carries, labeled like the one install writes; see "On a Mac with
// Atelier.app" in docs/operations.md.

// DefaultAppPath is where Atelier.app is installed.
const DefaultAppPath = "/Applications/Atelier.app"

// AppAgentPath is where Atelier.app carries the server's LaunchAgent,
// relative to the app.
var AppAgentPath = filepath.Join("Contents", "Library", "LaunchAgents", Label+".plist")

// AppRunsServer reports whether Atelier.app runs the server on this Mac: it
// does when the app at AppPath carries the server's agent.
func (m *Manager) AppRunsServer() bool {
	if m.Platform != MacOS || m.AppPath == "" {
		return false
	}
	info, err := os.Stat(m.appAgent())
	return err == nil && info.Mode().IsRegular()
}

func (m *Manager) appAgent() string { return filepath.Join(m.AppPath, AppAgentPath) }

func (m *Manager) launchd() Launchd {
	return Launchd{Label: Label, Path: m.UnitPath(), LogPath: m.LogPath(), UID: m.UID, Runner: m.Runner, Shared: m.AppRunsServer()}
}

// installBesideApp is Install when Atelier.app runs the server. It writes
// no agent, and removes one an earlier install wrote, which would hold the
// app's label; then, if serve is set, it points Tailscale Serve's :8443 at
// serve.sock, which the app leaves to the operator. Like Install, it
// refuses someone else's plist, and a :8443 taken, before changing anything.
func (m *Manager) installBesideApp(ctx context.Context, serve bool) (InstallResult, error) {
	result := InstallResult{Platform: m.Platform, Manager: m.ServiceManager(), Unit: m.Unit(), UnitPath: m.appAgent(), AppRunsServer: true}
	if serve {
		if err := needPaths(map[string]string{"serve.sock": m.ServeSocket}); err != nil {
			return result, err
		}
	}
	file, err := m.requireFile(true)
	if err != nil {
		return result, err
	}
	var served ServeStatus
	if serve {
		if served, err = m.checkServe(ctx, ServePort, m.ServeSocket, "atelier server install"); err != nil {
			return result, err
		}
	}
	if file == fileManaged {
		// launchd keeps running a server it loaded from the app's agent.
		if err := m.Controller().Uninstall(ctx); err != nil {
			return result, err
		}
		result.Removed = m.UnitPath()
	}
	if !serve {
		return result, nil
	}
	err = m.serve(ctx, served, &result)
	return result, err
}

// startBesideApp starts the server Atelier.app's agent runs. Only the app
// can load its agent, so when launchd hasn't, opening Atelier is the way.
func (m *Manager) startBesideApp(ctx context.Context) error {
	l := m.launchd()
	err := l.launchctl(ctx, "kickstart", l.service())
	if notFound(err) {
		return rpc.Errorf(rpc.CodeUnavailable, "launchd hasn't loaded Atelier.app's agent; open Atelier, which loads it, and allow it in Login Items if it isn't")
	}
	return err
}

// stopBesideApp stops the server Atelier.app's agent runs, leaving the agent
// loaded for start. The server exits cleanly on SIGTERM, which launchd
// doesn't restart.
func (m *Manager) stopBesideApp(ctx context.Context) error {
	l := m.launchd()
	state, err := l.State(ctx)
	if err != nil || state.PID == 0 {
		return err
	}
	return l.launchctl(ctx, "kill", "SIGTERM", l.service())
}
