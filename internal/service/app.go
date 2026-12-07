package service

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/jeremytondo/atelier/internal/rpc"
)

// On a desktop Mac, Atelier.app runs the server itself. It carries a
// LaunchAgent at AppAgentPath inside its bundle, labeled dev.atelier.server
// like the one install writes, whose BundleProgram is the app's own
// Contents/Helpers/atelier, and registers it with SMAppService whenever it
// opens. macOS then runs that server at every login and lists it in Login
// Items, and replacing the app replaces the server with it.
//
// install, uninstall, start, stop and status call this the app's agent. When
// there is one, install writes no agent of its own and only points Tailscale
// Serve at serve.sock, which the app never does by itself, since Tailscale
// may need the operator's permission.
//
// The two agents share the label, so launchd runs at most one of them: at
// login, whichever loads first runs and the other is refused. That is what
// keeps two servers from fighting over server.sock, but it leaves which
// server runs to chance, so an agent install wrote on such a Mac is reported
// as a conflict, and uninstall removes it without touching the app's.

// AppAgentPath is where Atelier.app carries the server's LaunchAgent,
// relative to the app.
var AppAgentPath = filepath.Join("Contents", "Library", "LaunchAgents", Label+".plist")

// AppAgent returns the plist of the LaunchAgent that Atelier.app carries for
// the server on this Mac, or "" when there is none. It looks, in order:
//
//   - around this binary, when it is the atelier in an app's
//     Contents/Helpers, as the one Homebrew or mise links onto PATH is;
//   - in Atelier.app in each of Applications;
//   - at what launchd has loaded as dev.atelier.server, when that came from
//     inside an app, wherever the app is.
//
// The first two need nothing running, so an app that hasn't been opened
// since it was installed or upgraded still counts. A launchd that can't be
// asked counts as having nothing loaded. It's always "" on Linux.
func (m *Manager) AppAgent(ctx context.Context) string {
	if m.Platform != MacOS {
		return ""
	}
	if app, ok := enclosingApp(m.Executable); ok {
		if plist := filepath.Join(app, AppAgentPath); isFile(plist) {
			return plist
		}
	}
	for _, dir := range m.Applications {
		if plist := filepath.Join(dir, "Atelier.app", AppAgentPath); filepath.IsAbs(dir) && isFile(plist) {
			return plist
		}
	}
	if state, err := m.launchd().State(ctx); err == nil && inApp(state.Definition) {
		return state.Definition
	}
	return ""
}

// enclosingApp is the app bundle whose Contents/Helpers holds exe.
func enclosingApp(exe string) (string, bool) {
	if !filepath.IsAbs(exe) {
		return "", false
	}
	helpers := filepath.Dir(exe)
	contents := filepath.Dir(helpers)
	app := filepath.Dir(contents)
	if filepath.Base(helpers) != "Helpers" || filepath.Base(contents) != "Contents" || filepath.Ext(app) != ".app" {
		return "", false
	}
	return app, true
}

// inApp reports whether plist is a LaunchAgent inside an app bundle, as
// SMAppService loads them, rather than one in a LaunchAgents folder.
func inApp(plist string) bool {
	return strings.Contains(plist, ".app/"+filepath.ToSlash(filepath.Dir(AppAgentPath))+"/")
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func (m *Manager) launchd() Launchd {
	return Launchd{Label: Label, Path: m.UnitPath(), LogPath: m.LogPath(), UID: m.UID, Runner: m.Runner}
}

// conflict explains a file at UnitPath on a Mac whose Atelier.app runs the
// server from agent, or is "" when there is none.
func (m *Manager) conflict(file unitFile, agent string) string {
	switch file {
	case fileManaged:
		return fmt.Sprintf("%s, from an earlier `atelier server install`, is also labeled %s, like Atelier.app's agent (%s), and launchd runs only whichever loads first; remove it with `atelier server uninstall --no-serve`, then reopen Atelier (`atelier-mac restart`) so it starts its server", m.UnitPath(), Label, agent)
	case fileForeign:
		return fmt.Sprintf("%s is also labeled %s, like Atelier.app's agent (%s), and launchd runs only whichever loads first; atelier didn't write it, so move it aside yourself, then reopen Atelier (`atelier-mac restart`) so it starts its server", m.UnitPath(), Label, agent)
	}
	return ""
}

// installBesideApp is Install on a Mac whose Atelier.app runs the server
// from agent: it writes no agent, and only points Tailscale Serve's :8443 at
// serve.sock, if serve is set.
func (m *Manager) installBesideApp(ctx context.Context, serve bool, agent string) (InstallResult, error) {
	result := InstallResult{Platform: m.Platform, Manager: m.ServiceManager(), Unit: m.Unit(), UnitPath: agent, AppAgent: agent}
	file, err := m.unitFile()
	if err != nil {
		return result, err
	}
	if conflict := m.conflict(file, agent); conflict != "" {
		result.Notes = append(result.Notes, conflict)
	}
	if !serve {
		result.Notes = append(result.Notes, "Atelier.app runs the server, and --no-serve leaves Tailscale Serve as is, so there was nothing to do")
		return result, nil
	}
	if err := needPaths(map[string]string{"serve.sock": m.ServeSocket}); err != nil {
		return result, err
	}
	if err := m.serveFree(ctx); err != nil {
		return result, err
	}
	if err := m.serve(ctx); err != nil {
		return result, err
	}
	result.Serve = &ServeMapping{HTTPSPort: ServePort, Target: m.serveTarget()}
	return result, nil
}

// startBesideApp starts the server Atelier.app's agent runs. Only the app
// can load its agent, so when launchd hasn't, opening Atelier is the way.
func (m *Manager) startBesideApp(ctx context.Context, agent string) error {
	l := m.launchd()
	loaded, err := l.loaded(ctx)
	if err != nil {
		return err
	}
	if !loaded {
		return rpc.Errorf(rpc.CodeUnavailable, "launchd hasn't loaded Atelier.app's agent (%s); open Atelier, which registers and starts it, and check `atelier-mac doctor` if it still isn't running", agent)
	}
	return l.launchctl(ctx, "kickstart", l.service())
}

// stopBesideApp stops the server Atelier.app's agent runs, leaving the agent
// loaded, so start can run it again. The server exits cleanly on SIGTERM,
// which launchd doesn't restart.
func (m *Manager) stopBesideApp(ctx context.Context) error {
	l := m.launchd()
	state, err := l.State(ctx)
	if err != nil || state.PID == 0 {
		return err
	}
	return l.launchctl(ctx, "kill", "SIGTERM", l.service())
}
