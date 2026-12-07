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

// makeApp puts an Atelier.app in dir, with the atelier in its Helpers and,
// if agent is set, the server's LaunchAgent, and returns the app's path.
func makeApp(t *testing.T, dir string, agent bool) string {
	t.Helper()
	app := filepath.Join(dir, "Atelier.app")
	files := []string{filepath.Join(app, "Contents", "Helpers", "atelier")}
	if agent {
		files = append(files, filepath.Join(app, AppAgentPath))
	}
	for _, file := range files {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return app
}

// printFrom is launchctl print's output for the server loaded from plist.
func printFrom(plist string) string {
	return "gui/501/dev.atelier.server = {\n\tpath = " + plist + "\n\tstate = running\n\tpid = 4242\n}"
}

func TestAppAgent(t *testing.T) {
	for name, tc := range map[string]struct {
		platform Platform
		// set arranges the Mac, and returns the agent AppAgent should find.
		set   func(t *testing.T, m *Manager, r *fakeRunner) string
		asked bool
	}{
		"linux": {Linux, func(t *testing.T, m *Manager, _ *fakeRunner) string {
			app := makeApp(t, t.TempDir(), true)
			m.Executable = filepath.Join(app, "Contents", "Helpers", "atelier")
			return ""
		}, false},
		"this binary is the app's": {MacOS, func(t *testing.T, m *Manager, _ *fakeRunner) string {
			app := makeApp(t, t.TempDir(), true)
			m.Executable = filepath.Join(app, "Contents", "Helpers", "atelier")
			return filepath.Join(app, AppAgentPath)
		}, false},
		"an app without the agent": {MacOS, func(t *testing.T, m *Manager, _ *fakeRunner) string {
			// As a release from before the app carried it.
			app := makeApp(t, t.TempDir(), false)
			m.Executable = filepath.Join(app, "Contents", "Helpers", "atelier")
			return ""
		}, true},
		"an app in Applications": {MacOS, func(t *testing.T, m *Manager, _ *fakeRunner) string {
			dir := t.TempDir()
			app := makeApp(t, dir, true)
			m.Executable = "/Users/me/.local/share/mise/installs/atelier/latest/atelier"
			m.Applications = []string{"relative", "/nonexistent", dir}
			return filepath.Join(app, AppAgentPath)
		}, false},
		"a relative Applications folder": {MacOS, func(t *testing.T, m *Manager, _ *fakeRunner) string {
			dir := t.TempDir()
			makeApp(t, dir, true)
			rel, err := filepath.Rel(mustGetwd(t), dir)
			if err != nil {
				t.Skip(err)
			}
			m.Applications = []string{rel}
			return ""
		}, true},
		"launchd runs an app's agent": {MacOS, func(_ *testing.T, _ *Manager, r *fakeRunner) string {
			plist := "/Volumes/Apps/Atelier.app/Contents/Library/LaunchAgents/dev.atelier.server.plist"
			r.reply(printCall, printFrom(plist), nil)
			return plist
		}, true},
		"launchd runs install's agent": {MacOS, func(_ *testing.T, m *Manager, r *fakeRunner) string {
			r.reply(printCall, printFrom(m.UnitPath()), nil)
			return ""
		}, true},
		"launchd can't be asked": {MacOS, func(_ *testing.T, _ *Manager, r *fakeRunner) string {
			r.reply(printCall, "", errors.New("launchctl print: Operation not permitted"))
			return ""
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			m, runner := testManager(t, tc.platform)
			want := tc.set(t, m, runner)
			if got := m.AppAgent(context.Background()); got != want {
				t.Errorf("AppAgent = %q, want %q", got, want)
			}
			if asked := len(runner.calls) > 0; asked != tc.asked {
				t.Errorf("calls = %q, want launchd asked: %v", runner.calls, tc.asked)
			}
		})
	}
}

func mustGetwd(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return wd
}

// besideApp is a Mac whose Atelier.app, in Applications, carries the agent.
func besideApp(t *testing.T) (*Manager, *fakeRunner, string) {
	t.Helper()
	m, runner := testManager(t, MacOS)
	dir := t.TempDir()
	makeApp(t, dir, true)
	m.Applications = []string{dir}
	return m, runner, filepath.Join(dir, "Atelier.app", AppAgentPath)
}

// installEarlier writes the agent an install on a Mac without the app wrote.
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

func TestInstallBesideApp(t *testing.T) {
	m, runner, agent := besideApp(t)
	result, err := m.Install(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	// Only Tailscale: nothing written, loaded or started.
	if diff := cmp.Diff([][]string{serveStatusCall, serveCall(m)}, runner.calls); diff != "" {
		t.Errorf("calls (-want +got):\n%s", diff)
	}
	if _, err := os.Stat(m.UnitPath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("wrote %s: %v", m.UnitPath(), err)
	}
	want := InstallResult{
		Platform: MacOS, Manager: "launchd", Unit: Label, UnitPath: agent, AppAgent: agent,
		Serve: &ServeMapping{HTTPSPort: "8443", Target: "unix:" + m.ServeSocket},
	}
	if diff := cmp.Diff(want, result); diff != "" {
		t.Errorf("result (-want +got):\n%s", diff)
	}
}

func TestInstallBesideAppNoServe(t *testing.T) {
	m, runner, _ := besideApp(t)
	m.Socket, m.ServeSocket = "", ""
	result, err := m.Install(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 0 {
		t.Errorf("ran %q", runner.calls)
	}
	if result.Serve != nil || len(result.Notes) != 1 || !strings.Contains(result.Notes[0], "nothing to do") {
		t.Errorf("result = %+v", result)
	}
}

func TestInstallBesideAppReportsTheConflict(t *testing.T) {
	for name, tc := range map[string]struct {
		write func(t *testing.T, m *Manager)
		want  string
	}{
		"install's": {installEarlier, "atelier server uninstall --no-serve"},
		"someone's": {func(t *testing.T, m *Manager) { writeForeign(t, m.UnitPath()) }, "atelier didn't write it"},
	} {
		t.Run(name, func(t *testing.T) {
			m, runner, _ := besideApp(t)
			tc.write(t, m)
			before, _ := os.ReadFile(m.UnitPath())
			result, err := m.Install(context.Background(), true)
			if err != nil {
				t.Fatal(err)
			}
			if len(result.Notes) != 1 || !strings.Contains(result.Notes[0], tc.want) || !strings.Contains(result.Notes[0], "atelier-mac restart") {
				t.Errorf("notes = %q, want one naming %q", result.Notes, tc.want)
			}
			if after, _ := os.ReadFile(m.UnitPath()); string(after) != string(before) {
				t.Errorf("the file changed:\n%s", after)
			}
			for _, call := range runner.calls {
				if call[0] == "launchctl" {
					t.Errorf("ran %q", call)
				}
			}
			if result.Serve == nil {
				t.Errorf("Serve wasn't configured: %+v", result)
			}
		})
	}
}

func TestInstallBesideAppServeErrors(t *testing.T) {
	m, runner, _ := besideApp(t)
	runner.reply("tailscale serve status --json", serveStatus("http://127.0.0.1:9000"), nil)
	_, err := m.Install(context.Background(), true)
	assertCode(t, err, rpc.CodeRefused)
	if diff := cmp.Diff([][]string{serveStatusCall}, runner.calls); diff != "" {
		t.Errorf("calls (-want +got):\n%s", diff)
	}

	m, runner, _ = besideApp(t)
	runner.reply(strings.Join(serveCall(m), " "), "", errors.New("tailscale serve: Access denied: serve config denied"))
	_, err = m.Install(context.Background(), true)
	if rpcErr := assertCode(t, err, rpc.CodeRefused); !strings.Contains(rpcErr.Message, "sudo tailscale set --operator=$USER") {
		t.Errorf("message = %q", rpcErr.Message)
	}
}

func TestUninstallBesideApp(t *testing.T) {
	for name, tc := range map[string]struct {
		earlier bool
		// loadedFrom is where launchd loaded the server from: "install" for
		// UnitPath, "app" for the app's agent, "" for not loaded.
		loadedFrom string
		bootout    bool
	}{
		"launchd runs install's": {true, "install", true},
		"launchd runs the app's": {true, "app", false},
		"launchd runs neither":   {true, "", false},
		"nothing install wrote":  {false, "app", false},
	} {
		t.Run(name, func(t *testing.T) {
			m, runner, agent := besideApp(t)
			if tc.earlier {
				installEarlier(t, m)
			}
			switch tc.loadedFrom {
			case "install":
				runner.reply(printCall, printFrom(m.UnitPath()), nil)
			case "app":
				runner.reply(printCall, printFrom(agent), nil)
			}
			result, err := m.Uninstall(context.Background(), false)
			if err != nil {
				t.Fatal(err)
			}
			bootout := false
			for _, call := range runner.calls {
				switch {
				case call[0] == "launchctl" && call[1] == "bootout":
					bootout = true
				case call[0] != "launchctl" || call[1] != "print":
					t.Errorf("ran %q", call)
				}
			}
			if bootout != tc.bootout {
				t.Errorf("booted out: %v, want %v", bootout, tc.bootout)
			}
			if _, err := os.Stat(m.UnitPath()); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s remains: %v", m.UnitPath(), err)
			}
			if _, err := os.Stat(agent); err != nil {
				t.Errorf("the app's agent is gone: %v", err)
			}
			last := result.Notes[len(result.Notes)-1]
			if !strings.Contains(last, agent) || strings.Contains(last, "atelier-mac restart") != tc.earlier {
				t.Errorf("notes = %q", result.Notes)
			}
			if (result.Removed != "") != tc.earlier {
				t.Errorf("result = %+v", result)
			}
		})
	}
}

func TestStatusBesideApp(t *testing.T) {
	m, runner, agent := besideApp(t)
	runner.reply(printCall, printFrom(agent), nil)
	runner.reply("tailscale serve status --json", serveStatus("unix:"+m.ServeSocket), nil)
	s, err := m.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !s.Installed || s.PID != 4242 || s.AppAgent != agent || s.UnitPath != agent || s.LoadedFrom != agent || s.Conflict != "" || s.StateError != "" {
		t.Errorf("status = %+v", s)
	}
	if s.State != "running" || !s.TailscaleServe.Configured {
		t.Errorf("status = %+v", s)
	}

	installEarlier(t, m)
	runner.reply(printCall, printFrom(m.UnitPath()), nil)
	s, err = m.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.Conflict, "atelier server uninstall --no-serve") || s.LoadedFrom != m.UnitPath() {
		t.Errorf("status = %+v", s)
	}
}

func TestStartStopBesideApp(t *testing.T) {
	m, runner, agent := besideApp(t)
	runner.reply(printCall, printFrom(agent), nil)
	for _, step := range []struct {
		run  func(context.Context) error
		want []string
	}{
		{m.Start, []string{"launchctl", "kickstart", "gui/501/dev.atelier.server"}},
		{m.Stop, []string{"launchctl", "kill", "SIGTERM", "gui/501/dev.atelier.server"}},
	} {
		runner.calls = nil
		if err := step.run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([][]string{{"launchctl", "print", "gui/501/dev.atelier.server"}, step.want}, runner.calls); diff != "" {
			t.Errorf("calls (-want +got):\n%s", diff)
		}
	}

	// Stopped already: nothing to signal.
	runner.reply(printCall, "gui/501/dev.atelier.server = {\n\tstate = not running\n}", nil)
	runner.calls = nil
	if err := m.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls := changing(runner.calls); len(calls) != 0 {
		t.Errorf("ran %q", calls)
	}

	// Only the app loads its agent.
	runner.reply(printCall, "", notLoaded)
	runner.calls = nil
	if rpcErr := assertCode(t, m.Start(context.Background()), rpc.CodeUnavailable); !strings.Contains(rpcErr.Message, "open Atelier") {
		t.Errorf("message = %q", rpcErr.Message)
	}
	if err := m.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls := changing(runner.calls); len(calls) != 0 {
		t.Errorf("ran %q", calls)
	}
}

// The agent Atelier.app carries is the one AppAgent looks for: its name and
// label are Label, it runs the app's atelier, and it logs where LogPath, and
// so `atelier server logs`, reads.
func TestAppAgentPlistMatches(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "mac", "App", "LaunchAgents", filepath.Base(AppAgentPath)))
	if err != nil {
		t.Fatal(err)
	}
	m, _ := testManager(t, MacOS)
	log, err := filepath.Rel(m.Home, m.LogPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"<key>Label</key>\n\t<string>" + Label + "</string>",
		"<key>BundleProgram</key>\n\t<string>Contents/Helpers/atelier</string>",
		"<string>server</string>\n\t\t<string>run</string>\n\t\t<string>--log</string>\n\t\t<string>~/" + log + "</string>",
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("the app's agent lacks %q", want)
		}
	}
}
