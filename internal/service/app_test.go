package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/jeremytondo/atelier/internal/rpc"
)

// besideApp is a Mac whose Atelier.app carries the server's agent, which it
// returns.
func besideApp(t *testing.T) (*Manager, *fakeRunner, string) {
	t.Helper()
	m, runner := testManager(t, MacOS)
	m.AppPath = filepath.Join(t.TempDir(), "Atelier.app")
	agent := filepath.Join(m.AppPath, AppAgentPath)
	if err := writeFile(agent, nil); err != nil {
		t.Fatal(err)
	}
	return m, runner, agent
}

// printFrom is launchctl print's output for the server loaded from plist.
func printFrom(plist string) string {
	return "gui/501/dev.atelier.server = {\n\tpath = " + plist + "\n\tstate = running\n\tpid = 4242\n}"
}

// installEarlier writes the agent an install wrote before the app ran the
// server.
func installEarlier(t *testing.T, m *Manager) {
	t.Helper()
	content, err := m.Render()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeFile(m.UnitPath(), content); err != nil {
		t.Fatal(err)
	}
}

func TestAppRunsServer(t *testing.T) {
	m, _, agent := besideApp(t)
	if !m.AppRunsServer() {
		t.Error("the app's agent wasn't found")
	}
	for name, change := range map[string]func(m *Manager){
		"linux":     func(m *Manager) { m.Platform = Linux },
		"no app":    func(m *Manager) { m.AppPath = "" },
		"elsewhere": func(m *Manager) { m.AppPath = filepath.Join(t.TempDir(), "Atelier.app") },
		// As a release from before the app carried the agent.
		"no agent": func(*Manager) {
			if err := os.Remove(agent); err != nil {
				t.Fatal(err)
			}
		},
	} {
		changed := *m
		change(&changed)
		if changed.AppRunsServer() {
			t.Errorf("%s: the app runs the server", name)
		}
	}
}

func TestInstallBesideApp(t *testing.T) {
	m, runner, agent := besideApp(t)
	result, err := m.Install(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	// Only Tailscale's :8443 is looked at: nothing written, loaded or
	// started.
	if diff := cmp.Diff([][]string{serveStatusCall}, runner.calls); diff != "" {
		t.Errorf("calls (-want +got):\n%s", diff)
	}
	if _, err := os.Stat(m.UnitPath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("wrote %s: %v", m.UnitPath(), err)
	}
	want := InstallResult{
		Platform: MacOS, Manager: "launchd", Unit: Label, UnitPath: agent, AppRunsServer: true,
	}
	if diff := cmp.Diff(want, result); diff != "" {
		t.Errorf("result (-want +got):\n%s", diff)
	}

	runner.calls = nil
	m.Socket = ""
	if _, err := m.Install(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 0 {
		t.Errorf("--no-serve ran %q", runner.calls)
	}
}

// TestInstallBesideAppRemovesOldServe turns off a Tailscale Serve :8443
// that still points at the server's serve.sock.
func TestInstallBesideAppRemovesOldServe(t *testing.T) {
	m, runner, _ := besideApp(t)
	runner.reply("tailscale serve status --json", serveStatus(oldServe(m)), nil)
	result, err := m.Install(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([][]string{serveStatusCall, serveOffCall}, runner.calls); diff != "" {
		t.Errorf("calls (-want +got):\n%s", diff)
	}
	if !result.ServeRemoved {
		t.Errorf("result = %+v", result)
	}
}

// An agent an earlier install wrote holds the app's label, so install
// removes it, stopping its server only when launchd loaded it from there.
func TestInstallBesideAppRemovesAnEarlierInstall(t *testing.T) {
	for name, tc := range map[string]struct {
		loadedFrom func(m *Manager, agent string) string
		bootout    bool
	}{
		"launchd runs install's": {func(m *Manager, _ string) string { return m.UnitPath() }, true},
		"launchd runs the app's": {func(_ *Manager, agent string) string { return agent }, false},
		"not loaded":             {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			m, runner, agent := besideApp(t)
			installEarlier(t, m)
			if tc.loadedFrom != nil {
				runner.reply(printCall, printFrom(tc.loadedFrom(m, agent)), nil)
			}
			result, err := m.Install(context.Background(), true)
			if err != nil {
				t.Fatal(err)
			}
			want := [][]string{serveStatusCall, {"launchctl", "print", "gui/501/dev.atelier.server"}}
			if tc.bootout {
				want = append(want, []string{"launchctl", "bootout", "gui/501/dev.atelier.server"})
			}
			if diff := cmp.Diff(want, runner.calls); diff != "" {
				t.Errorf("calls (-want +got):\n%s", diff)
			}
			if _, err := os.Stat(m.UnitPath()); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s remains: %v", m.UnitPath(), err)
			}
			if _, err := os.Stat(agent); err != nil {
				t.Errorf("the app's agent is gone: %v", err)
			}
			if result.Removed != m.UnitPath() || result.ServeRemoved {
				t.Errorf("result = %+v", result)
			}
		})
	}
}

func TestInstallBesideAppRefuses(t *testing.T) {
	// Someone else's plist is theirs to move.
	m, runner, _ := besideApp(t)
	writeForeign(t, m.UnitPath())
	_, err := m.Install(context.Background(), true)
	assertCode(t, err, rpc.CodeRefused)
	if len(runner.calls) != 0 {
		t.Errorf("ran %q after refusing", runner.calls)
	}

	// :8443 taken by something else: refused before an earlier install is
	// removed.
	m, runner, _ = besideApp(t)
	installEarlier(t, m)
	runner.reply("tailscale serve status --json", serveStatus("http://127.0.0.1:9000"), nil)
	_, err = m.Install(context.Background(), true)
	assertCode(t, err, rpc.CodeRefused)
	if diff := cmp.Diff([][]string{serveStatusCall}, runner.calls); diff != "" {
		t.Errorf("calls (-want +got):\n%s", diff)
	}
	if _, err := os.Stat(m.UnitPath()); err != nil {
		t.Errorf("the earlier install is gone: %v", err)
	}
}

// Without the app, uninstall stops whatever launchd has loaded under the
// label, whether or not its print names where from.
func TestUninstallWithoutAppStopsTheLoadedService(t *testing.T) {
	for name, out := range map[string]string{
		"no path line":    "gui/501/dev.atelier.server = {\n\tstate = running\n\tpid = 4242\n}",
		"another path":    printFrom("/elsewhere/dev.atelier.server.plist"),
		"the plist's own": "",
	} {
		t.Run(name, func(t *testing.T) {
			m, runner := testManager(t, MacOS)
			installEarlier(t, m)
			if out == "" {
				out = printFrom(m.UnitPath())
			}
			runner.reply(printCall, out, nil)
			if _, err := m.Uninstall(context.Background(), false); err != nil {
				t.Fatal(err)
			}
			want := [][]string{{"launchctl", "print", "gui/501/dev.atelier.server"}, {"launchctl", "bootout", "gui/501/dev.atelier.server"}}
			if diff := cmp.Diff(want, runner.calls); diff != "" {
				t.Errorf("calls (-want +got):\n%s", diff)
			}
			if _, err := os.Stat(m.UnitPath()); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s remains: %v", m.UnitPath(), err)
			}
		})
	}
}

// Uninstall leaves the app's agent, and its server, alone.
func TestUninstallBesideApp(t *testing.T) {
	m, runner, agent := besideApp(t)
	installEarlier(t, m)
	runner.reply(printCall, printFrom(agent), nil)
	result, err := m.Uninstall(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([][]string{{"launchctl", "print", "gui/501/dev.atelier.server"}}, runner.calls); diff != "" {
		t.Errorf("calls (-want +got):\n%s", diff)
	}
	if result.Removed != m.UnitPath() {
		t.Errorf("result = %+v", result)
	}
	if _, err := os.Stat(agent); err != nil {
		t.Errorf("the app's agent is gone: %v", err)
	}
}

func TestStatusBesideApp(t *testing.T) {
	m, runner, agent := besideApp(t)
	runner.reply(printCall, printFrom(agent), nil)
	s, err := m.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !s.Installed || !s.AppRunsServer || s.UnitPath != agent || s.State != "running" || s.StateError != "" {
		t.Errorf("status = %+v", s)
	}
}

func TestStartStopBesideApp(t *testing.T) {
	m, runner, agent := besideApp(t)
	runner.reply(printCall, printFrom(agent), nil)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"launchctl", "kickstart", "gui/501/dev.atelier.server"},
		{"launchctl", "print", "gui/501/dev.atelier.server"},
		{"launchctl", "kill", "SIGTERM", "gui/501/dev.atelier.server"},
	}
	if diff := cmp.Diff(want, runner.calls); diff != "" {
		t.Errorf("calls (-want +got):\n%s", diff)
	}

	// Stopped already, or not loaded: nothing to signal.
	for _, out := range []reply{{"gui/501/dev.atelier.server = {\n\tstate = not running\n}", nil}, {"", notLoaded}} {
		runner.reply(printCall, out.out, out.err)
		runner.calls = nil
		if err := m.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(runner.calls) != 1 {
			t.Errorf("ran %q", runner.calls)
		}
	}

	// Only the app loads its agent.
	runner.reply("launchctl kickstart gui/501/dev.atelier.server", "", notLoaded)
	if rpcErr := assertCode(t, m.Start(context.Background()), rpc.CodeUnavailable); !strings.Contains(rpcErr.Message, "open Atelier") {
		t.Errorf("message = %q", rpcErr.Message)
	}
}

// The agent Atelier.app carries is the one install looks for: its name and
// label are Label, and it runs the app's atelier, logging where LogPath,
// and so `atelier server logs`, reads.
func TestAppAgentPlistMatches(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "mac", "App", "LaunchAgents", filepath.Base(AppAgentPath)))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"<key>Label</key>\n\t<string>" + Label + "</string>",
		"<key>BundleProgram</key>\n\t<string>Contents/Helpers/atelier</string>",
		"<key>ATELIER_SERVER</key>\n\t\t<string>local</string>",
		"<key>ATELIER_HOST</key>\n\t\t<string></string>",
		"<string>server</string>\n\t\t<string>run</string>\n\t\t<string>--log</string>\n\t</array>",
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("the app's agent lacks %q", want)
		}
	}
}
