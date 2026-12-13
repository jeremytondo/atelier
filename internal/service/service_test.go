package service

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

// fakeRunner records the programs it's asked to run, and answers from
// queued, then replies, keyed by the command line joined with spaces.
// Anything else succeeds with no output.
type fakeRunner struct {
	calls   [][]string
	runs    [][]string
	replies map[string]reply
	// queued replies are used up one call at a time, before replies.
	queued map[string][]reply
}

type reply struct {
	out string
	err error
}

func (f *fakeRunner) Output(_ context.Context, name string, args ...string) (string, error) {
	call := append([]string{name}, args...)
	f.calls = append(f.calls, call)
	key := strings.Join(call, " ")
	if q := f.queued[key]; len(q) > 0 {
		f.queued[key] = q[1:]
		return q[0].out, q[0].err
	}
	r := f.replies[key]
	return r.out, r.err
}

func (f *fakeRunner) Run(_ context.Context, _, _ io.Writer, name string, args ...string) error {
	call := append([]string{name}, args...)
	f.runs = append(f.runs, call)
	return f.replies[strings.Join(call, " ")].err
}

func (f *fakeRunner) queue(call string, replies ...reply) {
	if f.queued == nil {
		f.queued = map[string][]reply{}
	}
	f.queued[call] = append(f.queued[call], replies...)
}

func (f *fakeRunner) reply(call string, out string, err error) {
	if f.replies == nil {
		f.replies = map[string]reply{}
	}
	f.replies[call] = reply{out, err}
}

// notLoaded is launchctl print's answer for a service launchd doesn't have.
var notLoaded = errors.New(`launchctl print gui/501/dev.atelier.server: Bad request. Could not find service "dev.atelier.server" in domain for user gui: 501`)

const printCall = "launchctl print gui/501/dev.atelier.server"

func testManager(t *testing.T, platform Platform) (*Manager, *fakeRunner) {
	t.Helper()
	home := t.TempDir()
	runner := &fakeRunner{}
	var socketDir string
	if platform == MacOS {
		socketDir = filepath.Join(home, "Library", "Application Support", "Atelier")
	} else {
		socketDir = filepath.Join(home, "run")
	}
	m, err := New(Config{
		Platform: platform,
		Home:     home,
		UID:      501,
		Binary:   "/opt/atelier/bin/atelier",
		Socket:   filepath.Join(socketDir, "server.sock"),
		Runner:   runner,
		ServerStatus: func(context.Context, string) (server.Status, error) {
			return server.Status{}, rpc.NewError(rpc.CodeUnavailable, "not running")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if platform == MacOS {
		runner.reply("launchctl print gui/501/dev.atelier.server", "", notLoaded)
	}
	return m, runner
}

var (
	serveStatusCall = []string{"tailscale", "serve", "status", "--json"}
	serveOffCall    = []string{"tailscale", "serve", "--https=8443", "off"}
)

// oldServe is the serve.sock an earlier server listened on beside m's
// server.sock, as Tailscale Serve names it.
func oldServe(m *Manager) string {
	return "unix:" + filepath.Join(filepath.Dir(m.Socket), "serve.sock")
}

func TestRenderSystemdUnit(t *testing.T) {
	m, _ := testManager(t, Linux)
	m.Binary = "/usr/local/bin/atelier"
	m.Socket = "/run/user/1000/atelier/server.sock"
	got, err := m.Render()
	if err != nil {
		t.Fatal(err)
	}
	want := "# Installed by `atelier server install`; `atelier server uninstall` removes it.\n" +
		"[Unit]\n" +
		"Description=Atelier server\n" +
		"Documentation=https://github.com/jeremytondo/atelier\n" +
		"\n" +
		"[Service]\n" +
		"Type=simple\n" +
		"UnsetEnvironment=ATELIER_SERVER ATELIER_HOST\n" +
		"ExecStart=/usr/local/bin/atelier server run --socket /run/user/1000/atelier/server.sock\n" +
		"Restart=on-failure\n" +
		"RestartSec=2\n" +
		"\n" +
		"[Install]\n" +
		"WantedBy=default.target\n"
	if diff := cmp.Diff(want, string(got)); diff != "" {
		t.Errorf("unit (-want +got):\n%s", diff)
	}
}

func TestRenderSystemdUnitQuotesPaths(t *testing.T) {
	m, _ := testManager(t, Linux)
	m.Binary = `/home/me/My Tools/50%/$HOME/"at"\elier`
	m.Socket = "/run/user/1000/a;b/server.sock"
	got, err := m.Render()
	if err != nil {
		t.Fatal(err)
	}
	want := `ExecStart="/home/me/My Tools/50%%/$$HOME/\"at\"\\elier" server run --socket "/run/user/1000/a;b/server.sock"`
	if !strings.Contains(string(got), "\n"+want+"\n") {
		t.Errorf("unit lacks\n%s\ngot:\n%s", want, got)
	}
}

func TestSystemdQuote(t *testing.T) {
	for arg, want := range map[string]string{
		"/usr/bin/atelier": "/usr/bin/atelier",
		"run":              "run",
		"":                 `""`,
		"a b":              `"a b"`,
		"100%":             "100%%",
		"$X":               "$$X",
		`a\b`:              `"a\\b"`,
		`say "hi"`:         `"say \"hi\""`,
		"it's":             `"it's"`,
		"a;b":              `"a;b"`,
		"tab\there":        "\"tab\there\"",
		"50% of $Y here":   `"50%% of $$Y here"`,
	} {
		if got := systemdQuote(arg); got != want {
			t.Errorf("systemdQuote(%q) = %s, want %s", arg, got, want)
		}
	}
}

func TestRenderRefusesNewlines(t *testing.T) {
	for _, platform := range []Platform{Linux, MacOS} {
		m, _ := testManager(t, platform)
		m.Binary = "/bin/at\nelier"
		if _, err := m.Render(); err == nil {
			t.Errorf("%s: Render accepted a path with a newline", platform)
		}
	}
	// PATH and the log, from the home directory, only go in the plist.
	linux, _ := testManager(t, Linux)
	linux.Home = "/home/a\nb"
	if _, err := linux.Render(); err != nil {
		t.Errorf("Linux checked what its unit doesn't hold: %v", err)
	}
	mac, _ := testManager(t, MacOS)
	mac.Home = "/Users/a\nb"
	if _, err := mac.Render(); err == nil {
		t.Errorf("macOS accepted a home with a newline")
	}
}

func TestRenderLaunchdPlist(t *testing.T) {
	m, _ := testManager(t, MacOS)
	m.Home = "/Users/A & B"
	m.Binary = "/Users/A & B/bin/<atelier>"
	m.Socket = `/Users/A & B/Library/Application Support/Atelier/"server".sock`
	got, err := m.Render()
	if err != nil {
		t.Fatal(err)
	}
	want := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<!-- Installed by ` + "`atelier server install`; `atelier server uninstall`" + ` removes it. -->
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>dev.atelier.server</string>
	<key>ProgramArguments</key>
	<array>
		<string>/Users/A &amp; B/bin/&lt;atelier&gt;</string>
		<string>server</string>
		<string>run</string>
		<string>--socket</string>
		<string>/Users/A &amp; B/Library/Application Support/Atelier/&#34;server&#34;.sock</string>
	</array>
	<key>EnvironmentVariables</key>
	<dict>
		<key>ATELIER_SERVER</key>
		<string>local</string>
		<key>ATELIER_HOST</key>
		<string></string>
		<key>PATH</key>
		<string>/Users/A &amp; B/.local/bin:/Users/A &amp; B/.local/share/mise/shims:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>
	</dict>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<dict>
		<key>SuccessfulExit</key>
		<false/>
	</dict>
	<key>StandardOutPath</key>
	<string>/Users/A &amp; B/Library/Logs/Atelier/server.log</string>
	<key>StandardErrorPath</key>
	<string>/Users/A &amp; B/Library/Logs/Atelier/server.log</string>
</dict>
</plist>
`
	if diff := cmp.Diff(want, string(got)); diff != "" {
		t.Errorf("plist (-want +got):\n%s", diff)
	}
	assertWellFormed(t, got)
}

// TestRenderLaunchdPlistIgnoresTheShell gives the server the same PATH
// whichever shell installs it, so installing again changes nothing.
func TestRenderLaunchdPlistIgnoresTheShell(t *testing.T) {
	m, _ := testManager(t, MacOS)
	t.Setenv("PATH", "/one/bin")
	first, err := m.Render()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "/another/bin:/usr/bin")
	if second, _ := m.Render(); !bytes.Equal(first, second) {
		t.Errorf("the plist follows the shell's PATH:\n%s\n%s", first, second)
	}
}

// assertWellFormed fails unless data is well-formed XML.
func assertWellFormed(t *testing.T, data []byte) {
	t.Helper()
	d := xml.NewDecoder(bytes.NewReader(data))
	for {
		_, err := d.Token()
		if err == io.EOF {
			return
		}
		if err != nil {
			t.Fatalf("plist isn't well-formed XML: %v\n%s", err, data)
		}
	}
}

func TestUnitPath(t *testing.T) {
	m, _ := testManager(t, Linux)
	if got, want := m.UnitPath(), filepath.Join(m.Home, ".config", "systemd", "user", "atelier.service"); got != want {
		t.Errorf("UnitPath = %s, want %s", got, want)
	}
	m.ConfigHome = "/xdg/config"
	if got, want := m.UnitPath(), "/xdg/config/systemd/user/atelier.service"; got != want {
		t.Errorf("with XDG_CONFIG_HOME, UnitPath = %s, want %s", got, want)
	}
	m.ConfigHome = "relative"
	if got, want := m.UnitPath(), filepath.Join(m.Home, ".config", "systemd", "user", "atelier.service"); got != want {
		t.Errorf("with a relative XDG_CONFIG_HOME, UnitPath = %s, want %s", got, want)
	}
	mac, _ := testManager(t, MacOS)
	if got, want := mac.UnitPath(), filepath.Join(mac.Home, "Library", "LaunchAgents", "dev.atelier.server.plist"); got != want {
		t.Errorf("macOS UnitPath = %s, want %s", got, want)
	}
}

func TestNewRejectsUnsupportedPlatform(t *testing.T) {
	_, err := New(Config{Platform: "windows", Home: "/h", Binary: "/b", Socket: "/s", Runner: &fakeRunner{}})
	var rpcErr *rpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.Data.Code != rpc.CodeNotSupported {
		t.Errorf("New(windows) = %v, want not_supported", err)
	}
}

func TestInstall(t *testing.T) {
	for _, tc := range []struct {
		platform Platform
		loaded   bool
		want     func(m *Manager) [][]string
	}{
		{Linux, false, func(m *Manager) [][]string {
			return [][]string{
				serveStatusCall,
				{"systemctl", "--user", "daemon-reload"},
				{"systemctl", "--user", "enable", "atelier.service"},
				{"systemctl", "--user", "restart", "atelier.service"},
			}
		}},
		{MacOS, false, func(m *Manager) [][]string {
			return [][]string{
				serveStatusCall,
				{"launchctl", "print", "gui/501/dev.atelier.server"},
				{"launchctl", "enable", "gui/501/dev.atelier.server"},
				{"launchctl", "bootstrap", "gui/501", m.UnitPath()},
			}
		}},
		{MacOS, true, func(m *Manager) [][]string {
			// It waits for bootout to finish before bootstrapping.
			return [][]string{
				serveStatusCall,
				{"launchctl", "print", "gui/501/dev.atelier.server"},
				{"launchctl", "bootout", "gui/501/dev.atelier.server"},
				{"launchctl", "print", "gui/501/dev.atelier.server"},
				{"launchctl", "print", "gui/501/dev.atelier.server"},
				{"launchctl", "enable", "gui/501/dev.atelier.server"},
				{"launchctl", "bootstrap", "gui/501", m.UnitPath()},
			}
		}},
	} {
		t.Run(fmt.Sprintf("%s loaded=%v", tc.platform, tc.loaded), func(t *testing.T) {
			m, runner := testManager(t, tc.platform)
			if tc.loaded {
				fastUnload(t)
				running := reply{"state = running", nil}
				runner.queue(printCall, running, running)
			}
			result, err := m.Install(context.Background(), true)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tc.want(m), runner.calls); diff != "" {
				t.Errorf("calls (-want +got):\n%s", diff)
			}
			want, _ := m.Render()
			got, err := os.ReadFile(m.UnitPath())
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != string(want) {
				t.Errorf("installed file differs from the rendered one:\n%s", got)
			}
			if result.ServeRemoved {
				t.Errorf("result = %+v, want it listening on tailnet://:8443 and nothing turned off", result)
			}
			if result.UnitPath != m.UnitPath() || result.Command[0] != m.Binary {
				t.Errorf("result = %+v", result)
			}
			if tc.platform == MacOS {
				if info, err := os.Stat(filepath.Dir(m.LogPath())); err != nil || !info.IsDir() {
					t.Errorf("log directory missing: %v", err)
				}
			}
		})
	}
}

func TestInstallRefusesOtherServeMapping(t *testing.T) {
	m, runner := testManager(t, Linux)
	runner.reply(strings.Join(serveStatusCall, " "), serveStatus("http://127.0.0.1:9999"), nil)
	_, err := m.Install(context.Background(), true)
	rpcErr := assertCode(t, err, rpc.CodeRefused)
	if !strings.Contains(rpcErr.Message, "http://127.0.0.1:9999") {
		t.Errorf("message = %q", rpcErr.Message)
	}
	if diff := cmp.Diff([][]string{serveStatusCall}, runner.calls); diff != "" {
		t.Errorf("calls (-want +got):\n%s", diff)
	}
	if _, err := os.Stat(m.UnitPath()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("wrote the unit: %v", err)
	}
}

// TestInstallRemovesOldServe turns off a Tailscale Serve :8443 that still
// points at serve.sock, before installing the service.
func TestInstallRemovesOldServe(t *testing.T) {
	for _, target := range []string{"", "unix:/elsewhere/atelier/serve.sock"} {
		for _, platform := range []Platform{Linux, MacOS} {
			t.Run(string(platform)+" "+target, func(t *testing.T) {
				m, runner := testManager(t, platform)
				if target == "" {
					target = oldServe(m)
				}
				runner.reply(strings.Join(serveStatusCall, " "), serveStatus(target), nil)
				result, err := m.Install(context.Background(), true)
				if err != nil {
					t.Fatal(err)
				}
				if !result.ServeRemoved {
					t.Errorf("result = %+v, want the old Serve mapping turned off", result)
				}
				if len(runner.calls) < 3 || !slices.Equal(runner.calls[0], serveStatusCall) || !slices.Equal(runner.calls[1], serveOffCall) {
					t.Errorf("calls = %q, want Serve's :8443 turned off first", runner.calls)
				}
			})
		}
	}
}

// TestInstallOffTailscale notes when there's no Tailscale Serve to look at,
// and installs all the same.
func TestInstallOffTailscale(t *testing.T) {
	for name, err := range map[string]error{
		"not installed": fmt.Errorf("tailscale: %w", exec.ErrNotFound),
		"not running":   errors.New("tailscale serve status --json: failed to connect to local tailscaled"),
	} {
		t.Run(name, func(t *testing.T) {
			m, runner := testManager(t, Linux)
			runner.reply(strings.Join(serveStatusCall, " "), "", err)
			result, err := m.Install(context.Background(), true)
			if err != nil {
				t.Fatal(err)
			}
			if result.ServeRemoved || len(result.Notes) != 1 {
				t.Errorf("result = %+v, want one note", result)
			}
			if _, err := os.Stat(m.UnitPath()); err != nil {
				t.Errorf("the unit wasn't installed: %v", err)
			}
		})
	}
}

func TestInstallHonorsXDGConfigHome(t *testing.T) {
	m, _ := testManager(t, Linux)
	m.ConfigHome = filepath.Join(m.Home, "xdg")
	if _, err := m.Install(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(m.Home, "xdg", "systemd", "user", "atelier.service")); err != nil {
		t.Error(err)
	}
}

func TestInstallWithoutServe(t *testing.T) {
	for _, platform := range []Platform{Linux, MacOS} {
		t.Run(string(platform), func(t *testing.T) {
			m, runner := testManager(t, platform)
			result, err := m.Install(context.Background(), false)
			if err != nil {
				t.Fatal(err)
			}
			if result.ServeRemoved || len(result.Notes) != 0 {
				t.Errorf("result = %+v, want Tailscale untouched", result)
			}
			for _, call := range runner.calls {
				if call[0] == "tailscale" {
					t.Errorf("--no-serve ran %q", call)
				}
			}
		})
	}
}

func TestInstallUpdatesItsOwnFile(t *testing.T) {
	m, _ := testManager(t, Linux)
	if _, err := m.Install(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	m.Binary = "/new/atelier"
	if _, err := m.Install(context.Background(), true); err != nil {
		t.Fatalf("reinstall: %v", err)
	}
	got, _ := os.ReadFile(m.UnitPath())
	if !strings.Contains(string(got), "ExecStart=/new/atelier server run") {
		t.Errorf("reinstall didn't update the unit:\n%s", got)
	}
}

func TestInstallRefusesForeignFile(t *testing.T) {
	for _, platform := range []Platform{Linux, MacOS} {
		t.Run(string(platform), func(t *testing.T) {
			m, runner := testManager(t, platform)
			writeForeign(t, m.UnitPath())
			_, err := m.Install(context.Background(), true)
			assertCode(t, err, rpc.CodeRefused)
			if len(runner.calls) != 0 {
				t.Errorf("ran %q after refusing", runner.calls)
			}
			if got, _ := os.ReadFile(m.UnitPath()); string(got) != "mine\n" {
				t.Errorf("foreign file changed: %q", got)
			}
		})
	}
}

func writeForeign(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertCode(t *testing.T, err error, code rpc.ErrorCode) *rpc.Error {
	t.Helper()
	var rpcErr *rpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.Data.Code != code {
		t.Fatalf("error = %v, want %s", err, code)
	}
	return rpcErr
}

func TestInstallServeErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		code rpc.ErrorCode
		want string
	}{
		"operator": {
			err:  errors.New("tailscale serve --bg --yes --https=8443 unix:/s: Access denied: serve config denied"),
			code: rpc.CodeRefused,
			want: "sudo tailscale set --operator=$USER",
		},
		"root only": {
			// tailscaled, to its operator, while Serve serves a Unix socket.
			err:  errors.New("tailscale serve --https=8443 off: sending serve config: 401 Unauthorized: must be root to serve a path or Unix socket"),
			code: rpc.CodeRefused,
			want: "Run `sudo tailscale serve --https=8443 off` yourself, or `atelier setup`, which changes Serve as root,",
		},
		"unauthorized": {
			err:  errors.New("tailscale serve: 403 Unauthorized"),
			code: rpc.CodeRefused,
			want: "sudo tailscale set --operator=$USER",
		},
		"other": {
			err:  errors.New("tailscale serve: something broke"),
			code: rpc.CodeUnavailable,
			want: "tailscale status",
		},
	} {
		for _, platform := range []Platform{Linux, MacOS} {
			t.Run(name+" "+string(platform), func(t *testing.T) {
				m, runner := testManager(t, platform)
				runner.reply(strings.Join(serveStatusCall, " "), serveStatus(oldServe(m)), nil)
				runner.reply(strings.Join(serveOffCall, " "), "", tc.err)
				_, err := m.Install(context.Background(), true)
				rpcErr := assertCode(t, err, tc.code)
				if !strings.Contains(rpcErr.Message, tc.want) || !strings.Contains(rpcErr.Message, "atelier server install") {
					t.Errorf("message %q doesn't suggest %q and a retry", rpcErr.Message, tc.want)
				}
				// A refusal offers the exact command to run as root, and
				// the operator only when that would help.
				if tc.code == rpc.CodeRefused && !strings.Contains(rpcErr.Message, "`sudo "+ShellJoin(serveOffCall)+"`") {
					t.Errorf("message %q doesn't offer the command as root", rpcErr.Message)
				}
				if operator := strings.Contains(rpcErr.Message, "--operator"); tc.code == rpc.CodeRefused && operator == strings.Contains(tc.err.Error(), "must be root") {
					t.Errorf("message %q offers the operator wrongly", rpcErr.Message)
				}
				if _, err := os.Stat(m.UnitPath()); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("installed the service anyway: %v", err)
				}
			})
		}
	}
}

func TestInstallSystemdUnreachable(t *testing.T) {
	m, runner := testManager(t, Linux)
	runner.reply("systemctl --user daemon-reload", "", errors.New("systemctl --user daemon-reload: Failed to connect to bus: No medium found"))
	_, err := m.Install(context.Background(), true)
	rpcErr := assertCode(t, err, rpc.CodeUnavailable)
	if !strings.Contains(rpcErr.Message, "loginctl enable-linger") {
		t.Errorf("message %q doesn't mention linger", rpcErr.Message)
	}
}

const serveStatusTemplate = `{
	"TCP": {"443": {"HTTPS": true}, "7297": {"HTTPS": true}, "8443": {"HTTPS": true}},
	"Web": {
		"ws1.example.ts.net:443": {"Handlers": {"/": {"Proxy": "http://127.0.0.1:3773"}}},
		"ws1.example.ts.net:7297": {"Handlers": {"/": {"Proxy": "unix:/run/user/1000/rex-serve.sock"}}},
		"ws1.example.ts.net:8443": {"Handlers": {"/": {"Proxy": %q}}}
	}
}`

func serveStatus(target string) string { return fmt.Sprintf(serveStatusTemplate, target) }

func TestUninstall(t *testing.T) {
	for _, platform := range []Platform{Linux, MacOS} {
		t.Run(string(platform), func(t *testing.T) {
			m, runner := testManager(t, platform)
			if _, err := m.Install(context.Background(), true); err != nil {
				t.Fatal(err)
			}
			runner.calls = nil
			runner.reply("tailscale serve status --json", serveStatus(oldServe(m)), nil)
			if platform == MacOS {
				runner.reply("launchctl print gui/501/dev.atelier.server", "state = running", nil)
			}
			result, err := m.Uninstall(context.Background(), true)
			if err != nil {
				t.Fatal(err)
			}
			want := [][]string{
				{"tailscale", "serve", "status", "--json"},
				{"tailscale", "serve", "--https=8443", "off"},
			}
			if platform == Linux {
				want = append(want,
					[]string{"systemctl", "--user", "disable", "--now", "atelier.service"},
					[]string{"systemctl", "--user", "daemon-reload"})
			} else {
				want = append(want,
					[]string{"launchctl", "print", "gui/501/dev.atelier.server"},
					[]string{"launchctl", "bootout", "gui/501/dev.atelier.server"})
			}
			if diff := cmp.Diff(want, runner.calls); diff != "" {
				t.Errorf("calls (-want +got):\n%s", diff)
			}
			if _, err := os.Stat(m.UnitPath()); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("unit file remains: %v", err)
			}
			if result.Removed != m.UnitPath() || !result.ServeRemoved {
				t.Errorf("result = %+v", result)
			}
		})
	}
}

func TestUninstallLeavesOtherServeMappings(t *testing.T) {
	for _, platform := range []Platform{Linux, MacOS} {
		t.Run(string(platform), func(t *testing.T) {
			m, runner := testManager(t, platform)
			runner.reply("tailscale serve status --json", serveStatus("http://127.0.0.1:9000"), nil)
			result, err := m.Uninstall(context.Background(), true)
			if err != nil {
				t.Fatal(err)
			}
			// Nothing installed: only the Serve config is read.
			if diff := cmp.Diff([][]string{{"tailscale", "serve", "status", "--json"}}, runner.calls); diff != "" {
				t.Errorf("calls (-want +got):\n%s", diff)
			}
			if result.ServeRemoved || result.Removed != "" || len(result.Notes) != 2 {
				t.Errorf("result = %+v", result)
			}
		})
	}
}

func TestUninstallWithoutTailscale(t *testing.T) {
	m, runner := testManager(t, Linux)
	if _, err := m.Install(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	runner.reply("tailscale serve status --json", "", fmt.Errorf("tailscale: %w", exec.ErrNotFound))
	result, err := m.Uninstall(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if result.Removed == "" {
		t.Errorf("result = %+v", result)
	}
}

func TestUninstallRemovesServiceDespiteTailscaleFailure(t *testing.T) {
	m, runner := testManager(t, Linux)
	if _, err := m.Install(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	runner.reply("tailscale serve status --json", serveStatus(oldServe(m)), nil)
	runner.reply("tailscale serve --https=8443 off", "", errors.New("tailscale serve --https=8443 off: Access denied: serve config denied"))
	result, err := m.Uninstall(context.Background(), true)
	rpcErr := assertCode(t, err, rpc.CodeRefused)
	if !strings.Contains(rpcErr.Message, "atelier server uninstall") {
		t.Errorf("message %q doesn't suggest retrying uninstall", rpcErr.Message)
	}
	if result.Removed == "" {
		t.Errorf("the service wasn't removed: %+v", result)
	}
}

func TestUninstallRefusesForeignFile(t *testing.T) {
	for _, platform := range []Platform{Linux, MacOS} {
		t.Run(string(platform), func(t *testing.T) {
			m, runner := testManager(t, platform)
			writeForeign(t, m.UnitPath())
			_, err := m.Uninstall(context.Background(), true)
			assertCode(t, err, rpc.CodeRefused)
			if len(runner.calls) != 0 {
				t.Errorf("ran %q after refusing", runner.calls)
			}
			if _, err := os.Stat(m.UnitPath()); err != nil {
				t.Errorf("foreign file removed: %v", err)
			}
		})
	}
}

func TestStartStop(t *testing.T) {
	for _, tc := range []struct {
		platform Platform
		loaded   bool
		start    [][]string
		stop     [][]string
	}{
		{Linux, false,
			[][]string{{"systemctl", "--user", "start", "atelier.service"}},
			[][]string{{"systemctl", "--user", "stop", "atelier.service"}}},
		{MacOS, true,
			[][]string{{"launchctl", "print", "gui/501/dev.atelier.server"}, {"launchctl", "kickstart", "gui/501/dev.atelier.server"}},
			[][]string{{"launchctl", "print", "gui/501/dev.atelier.server"}, {"launchctl", "bootout", "gui/501/dev.atelier.server"}}},
		{MacOS, false,
			[][]string{{"launchctl", "print", "gui/501/dev.atelier.server"}, {"launchctl", "bootstrap", "gui/501", "PLIST"}},
			[][]string{{"launchctl", "print", "gui/501/dev.atelier.server"}}},
	} {
		t.Run(fmt.Sprintf("%s loaded=%v", tc.platform, tc.loaded), func(t *testing.T) {
			m, runner := testManager(t, tc.platform)
			if _, err := m.Install(context.Background(), false); err != nil {
				t.Fatal(err)
			}
			if tc.loaded {
				runner.reply("launchctl print gui/501/dev.atelier.server", "state = running", nil)
			}
			for _, step := range []struct {
				run  func(context.Context) error
				want [][]string
			}{{m.Start, tc.start}, {m.Stop, tc.stop}} {
				runner.calls = nil
				if err := step.run(context.Background()); err != nil {
					t.Fatal(err)
				}
				for _, call := range step.want {
					for i, arg := range call {
						if arg == "PLIST" {
							call[i] = m.UnitPath()
						}
					}
				}
				if diff := cmp.Diff(step.want, runner.calls); diff != "" {
					t.Errorf("calls (-want +got):\n%s", diff)
				}
			}
		})
	}
}

func TestStartStopNotInstalled(t *testing.T) {
	for _, platform := range []Platform{Linux, MacOS} {
		m, runner := testManager(t, platform)
		assertCode(t, m.Start(context.Background()), rpc.CodeNotFound)
		assertCode(t, m.Stop(context.Background()), rpc.CodeNotFound)
		if len(runner.calls) != 0 {
			t.Errorf("%s: ran %q", platform, runner.calls)
		}
	}
}

func TestStatusLinux(t *testing.T) {
	m, runner := testManager(t, Linux)
	if _, err := m.Install(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	runner.reply("systemctl --user show --timestamp=utc atelier.service --property=LoadState,ActiveState,SubState,UnitFileState,MainPID,ActiveEnterTimestamp",
		"LoadState=loaded\nActiveState=active\nSubState=running\nUnitFileState=enabled\nMainPID=4242\nActiveEnterTimestamp=Sun 2026-11-29 06:55:24 UTC", nil)
	runner.reply("tailscale status --json", `{"BackendState": "Running"}`, nil)
	runner.calls = nil
	m.ServerStatus = func(_ context.Context, path string) (server.Status, error) {
		if path != m.Socket {
			t.Errorf("asked %s, not server.sock", path)
		}
		return server.Status{Listeners: []server.ListenerInfo{
			{Endpoint: "unix://" + m.Socket, Admission: server.PeerCredentials, Primary: true},
			{Endpoint: "tailnet://:8443", Admission: server.TailscaleOwner, Addresses: []string{"100.64.0.1:8443", "[fd7a:115c:a1e0::1]:8443"}},
		}}, nil
	}
	got, err := m.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := Status{
		Platform:     Linux,
		Manager:      "systemd",
		Unit:         "atelier.service",
		UnitPath:     m.UnitPath(),
		Installed:    true,
		State:        "active",
		Detail:       "running, enabled",
		ServerSocket: SocketStatus{Path: m.Socket, Answering: true},
		Tailnet:      TailnetStatus{OnTailnet: true, Endpoint: "tailnet://:8443", Listening: true, Addresses: []string{"100.64.0.1:8443", "[fd7a:115c:a1e0::1]:8443"}},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("status (-want +got):\n%s", diff)
	}
	for _, call := range runner.calls {
		if slices.Equal(call, serveStatusCall) {
			t.Error("status read Tailscale Serve's config")
		}
	}
}

// TestStatusTailnet reports the tailnet listener as the server describes
// it.
func TestStatusTailnet(t *testing.T) {
	for name, tc := range map[string]struct {
		listener *server.ListenerInfo
		want     TailnetStatus
	}{
		"listening": {
			&server.ListenerInfo{Endpoint: "tailnet://:8443", Admission: server.TailscaleOwner, Addresses: []string{"100.64.0.1:8443"}},
			TailnetStatus{Endpoint: "tailnet://:8443", Listening: true, Addresses: []string{"100.64.0.1:8443"}},
		},
		"partly": {
			&server.ListenerInfo{Endpoint: "tailnet://:8443", Admission: server.TailscaleOwner, Addresses: []string{"100.64.0.1:8443"}, Problem: "listen tcp [fd7a:115c:a1e0::1]:8443: bind: address already in use"},
			TailnetStatus{Endpoint: "tailnet://:8443", Addresses: []string{"100.64.0.1:8443"}, Problem: "listen tcp [fd7a:115c:a1e0::1]:8443: bind: address already in use"},
		},
		"off the tailnet": {
			&server.ListenerInfo{Endpoint: "tailnet://:8443", Admission: server.TailscaleOwner, Problem: "this machine isn't on the tailnet: tailscale isn't installed"},
			TailnetStatus{Endpoint: "tailnet://:8443", Problem: "this machine isn't on the tailnet: tailscale isn't installed"},
		},
		"listening, Tailscale unreadable": {
			&server.ListenerInfo{Endpoint: "tailnet://:8443", Admission: server.TailscaleOwner, Addresses: []string{"100.64.0.1:8443"}, Warning: "can't read this machine's tailnet addresses: timeout"},
			TailnetStatus{Endpoint: "tailnet://:8443", Listening: true, Addresses: []string{"100.64.0.1:8443"}, Warning: "can't read this machine's tailnet addresses: timeout"},
		},
		"an older server, through Serve": {
			&server.ListenerInfo{Endpoint: "tailnet-serve:///run/user/501/atelier/serve.sock", Admission: server.TailscaleOwner},
			TailnetStatus{Endpoint: "tailnet://:8443", Problem: "the running server is an older atelier, with no tailnet:// listener; restart it, with `atelier server install` or, beside Atelier.app, `atelier mac restart`"},
		},
		"an older server": {
			nil,
			TailnetStatus{Endpoint: "tailnet://:8443", Problem: "the running server is an older atelier, with no tailnet:// listener; restart it, with `atelier server install` or, beside Atelier.app, `atelier mac restart`"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			m, _ := testManager(t, MacOS)
			m.ServerStatus = func(context.Context, string) (server.Status, error) {
				st := server.Status{Listeners: []server.ListenerInfo{{Endpoint: "unix://" + m.Socket, Admission: server.PeerCredentials, Primary: true}}}
				if tc.listener != nil {
					st.Listeners = append(st.Listeners, *tc.listener)
				}
				return st, nil
			}
			got, err := m.Status(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tc.want, got.Tailnet); diff != "" {
				t.Errorf("tailnet (-want +got):\n%s", diff)
			}
		})
	}
}

func TestStatusMacOSStopped(t *testing.T) {
	m, _ := testManager(t, MacOS)
	got, err := m.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := Status{
		Platform:     MacOS,
		Manager:      "launchd",
		Unit:         "dev.atelier.server",
		UnitPath:     m.UnitPath(),
		State:        "not_loaded",
		ServerSocket: SocketStatus{Path: m.Socket, Error: "unavailable: not running"},
		Tailnet:      TailnetStatus{Endpoint: "tailnet://:8443", Problem: "the server doesn't answer on server.sock, so it can't say"},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("status (-want +got):\n%s", diff)
	}
}

func TestStatusMacOSRunning(t *testing.T) {
	m, runner := testManager(t, MacOS)
	runner.reply(printCall, launchctlPrint, nil)
	runner.reply("tailscale status --json", "", errors.New("tailscale status --json: failed to connect to local tailscaled"))
	got, err := m.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "running" || got.Detail != "pid 4242" {
		t.Errorf("state = %q (%q), want running (pid 4242)", got.State, got.Detail)
	}
	if got.Tailnet.OnTailnet {
		t.Errorf("tailnet = %+v, want it off the tailnet", got.Tailnet)
	}
}

func TestLogs(t *testing.T) {
	m, runner := testManager(t, Linux)
	if err := m.Logs(context.Background(), io.Discard, io.Discard, 50, true); err != nil {
		t.Fatal(err)
	}
	if err := m.Logs(context.Background(), io.Discard, io.Discard, 10, false); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"journalctl", "--user", "--unit", "atelier.service", "--no-pager", "--lines", "50", "--follow"},
		{"journalctl", "--user", "--unit", "atelier.service", "--no-pager", "--lines", "10"},
	}
	if diff := cmp.Diff(want, runner.runs); diff != "" {
		t.Errorf("runs (-want +got):\n%s", diff)
	}

	mac, runner := testManager(t, MacOS)
	assertCode(t, mac.Logs(context.Background(), io.Discard, io.Discard, 50, false), rpc.CodeNotFound)
	if err := os.MkdirAll(filepath.Dir(mac.LogPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mac.LogPath(), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := mac.Logs(context.Background(), io.Discard, io.Discard, 50, true); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([][]string{{"tail", "-n", "50", "-F", "--", mac.LogPath()}}, runner.runs); diff != "" {
		t.Errorf("runs (-want +got):\n%s", diff)
	}
	assertCode(t, m.Logs(context.Background(), io.Discard, io.Discard, -1, false), rpc.CodeBadRequest)
}

// launchctlPrint is launchctl print's output for a running agent, trimmed.
// Its nested dictionaries have states of their own.
const launchctlPrint = `gui/501/dev.atelier.server = {
	active count = 1
	path = /Users/me/Library/LaunchAgents/dev.atelier.server.plist
	type = LaunchAgent
	state = running

	program = /usr/local/bin/atelier
	arguments = {
		/usr/local/bin/atelier
		server
		run
	}

	resource coalition = {
		ID = 1234
		type = resource
		state = active
	}

	jetsam coalition = {
		ID = 1235
		type = jetsam
		state = active
	}

	pid = 4242
	immediate reason = speculative
	endpoints = {
		"com.example.x" = {
			port = 0x1234
			active = 0
			state = inactive
		}
	}
}`

func TestLaunchdStateReadsOnlyTheService(t *testing.T) {
	m, runner := testManager(t, MacOS)
	runner.reply(printCall, launchctlPrint, nil)
	got, err := m.Controller().State(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := (UnitState{State: "running", Detail: "pid 4242", PID: 4242, Definition: "/Users/me/Library/LaunchAgents/dev.atelier.server.plist"}); got != want {
		t.Errorf("State = %+v, want %+v", got, want)
	}
	// A nested dictionary's state and pid aren't the service's.
	runner.reply(printCall, "gui/501/dev.atelier.server = {\n\tstate = waiting\n\tjetsam coalition = {\n\t\tstate = active\n\t\tpid = 1\n\t}\n}", nil)
	if got, _ := m.Controller().State(context.Background()); got != (UnitState{State: "waiting"}) {
		t.Errorf("State = %+v, want waiting with no pid", got)
	}
}

// fastUnload shortens how long launchd's Install waits for bootout.
func fastUnload(t *testing.T) {
	t.Helper()
	timeout, poll := unloadTimeout, unloadPoll
	t.Cleanup(func() { unloadTimeout, unloadPoll = timeout, poll })
	unloadTimeout, unloadPoll = 50*time.Millisecond, time.Millisecond
}

func TestInstallLaunchdNeverUnloads(t *testing.T) {
	fastUnload(t)
	m, runner := testManager(t, MacOS)
	runner.reply(printCall, "state = running", nil)
	_, err := m.Install(context.Background(), true)
	rpcErr := assertCode(t, err, rpc.CodeUnavailable)
	if !strings.Contains(rpcErr.Message, "after `launchctl bootout`") {
		t.Errorf("message = %q", rpcErr.Message)
	}
	for _, call := range runner.calls {
		if call[1] == "bootstrap" {
			t.Errorf("ran %q though the old service never unloaded", call)
		}
	}
	if _, err := os.Stat(m.UnitPath()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("wrote the plist: %v", err)
	}
}

func TestInstallLaunchdWaitHonorsContext(t *testing.T) {
	m, runner := testManager(t, MacOS)
	runner.reply(printCall, "state = running", nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Install(ctx, true); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

func TestLaunchctlPrintErrors(t *testing.T) {
	m, runner := testManager(t, MacOS)
	if _, err := m.Install(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	runner.reply(printCall, "", errors.New("launchctl print gui/501/dev.atelier.server: Operation not permitted"))
	runner.calls = nil

	assertCode(t, m.Stop(context.Background()), rpc.CodeUnavailable)
	assertCode(t, m.Start(context.Background()), rpc.CodeUnavailable)
	_, err := m.Uninstall(context.Background(), false)
	assertCode(t, err, rpc.CodeUnavailable)
	if _, err := os.Stat(m.UnitPath()); err != nil {
		t.Errorf("uninstall removed the plist without unloading it: %v", err)
	}
	for _, call := range runner.calls {
		if call[1] != "print" {
			t.Errorf("ran %q after print failed", call)
		}
	}

	s, err := m.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s.State != "unknown" || !strings.Contains(s.StateError, "Operation not permitted") || !s.Installed {
		t.Errorf("status = %+v", s)
	}
}

func TestUninstallJoinsErrors(t *testing.T) {
	m, runner := testManager(t, Linux)
	if _, err := m.Install(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	runner.reply("tailscale serve status --json", serveStatus(oldServe(m)), nil)
	runner.reply("tailscale serve --https=8443 off", "", errors.New("tailscale serve --https=8443 off: Access denied: serve config denied"))
	runner.reply("systemctl --user disable --now atelier.service", "", errors.New("systemctl --user disable --now atelier.service: Failed to connect to bus"))
	result, err := m.Uninstall(context.Background(), true)
	// One *rpc.Error, not a joined error, so the CLI reads its code.
	rpcErr, ok := err.(*rpc.Error)
	if !ok {
		t.Fatalf("err = %T %v, want *rpc.Error", err, err)
	}
	if rpcErr.Data.Code != rpc.CodeUnavailable {
		t.Errorf("code = %s, want the service's unavailable", rpcErr.Data.Code)
	}
	for _, want := range []string{"Failed to connect to bus", "Access denied", "refused:"} {
		if !strings.Contains(rpcErr.Message, want) {
			t.Errorf("message lacks %q: %s", want, rpcErr.Message)
		}
	}
	if result.Removed != "" {
		t.Errorf("result = %+v", result)
	}
}

func TestUninstallNoServe(t *testing.T) {
	m, runner := testManager(t, Linux)
	if _, err := m.Install(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	runner.calls = nil
	m.Socket = ""
	result, err := m.Uninstall(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range runner.calls {
		if call[0] == "tailscale" {
			t.Errorf("--no-serve ran %q", call)
		}
	}
	if result.Removed == "" || len(result.Notes) != 1 {
		t.Errorf("result = %+v", result)
	}
}

func TestUninstallTailscaleDown(t *testing.T) {
	for name, set := range map[string]func(*Manager, *fakeRunner){
		"tailscaled stopped": func(_ *Manager, r *fakeRunner) {
			r.reply("tailscale serve status --json", "", errors.New("tailscale serve status --json: failed to connect to local tailscaled; it doesn't appear to be running (sudo systemctl start tailscaled ?)"))
		},
		"logged out": func(m *Manager, r *fakeRunner) {
			r.reply("tailscale serve status --json", serveStatus(oldServe(m)), nil)
			r.reply("tailscale serve --https=8443 off", "", errors.New("tailscale serve --https=8443 off: Logged out."))
		},
	} {
		t.Run(name, func(t *testing.T) {
			m, runner := testManager(t, Linux)
			if _, err := m.Install(context.Background(), false); err != nil {
				t.Fatal(err)
			}
			set(m, runner)
			result, err := m.Uninstall(context.Background(), true)
			if err != nil {
				t.Fatal(err)
			}
			if result.Removed == "" || result.ServeRemoved || len(result.Notes) != 1 || !strings.Contains(result.Notes[0], "tailscale serve --https=8443 off") {
				t.Errorf("result = %+v", result)
			}
		})
	}
}

func TestTailnetStatusDescribe(t *testing.T) {
	for want, tn := range map[string]TailnetStatus{
		"listening at 100.64.0.1:8443":                                  {OnTailnet: true, Listening: true, Addresses: []string{"100.64.0.1:8443"}},
		"listening at 100.64.0.1:8443 (can't read)":                     {OnTailnet: true, Listening: true, Addresses: []string{"100.64.0.1:8443"}, Warning: "can't read"},
		"off the tailnet":                                               {Problem: "Stopped"},
		"listening at 100.64.0.1:8443 only: listen tcp: address in use": {OnTailnet: true, Addresses: []string{"100.64.0.1:8443"}, Problem: "listen tcp: address in use"},
		"not listening: the server doesn't answer":                      {OnTailnet: true, Problem: "the server doesn't answer"},
		"not listening":                                                 {OnTailnet: true},
	} {
		if got := tn.Describe(); got != want {
			t.Errorf("%+v.Describe() = %q, want %q", tn, got, want)
		}
	}
}

func TestStatusRefusedOnServerSock(t *testing.T) {
	m, _ := testManager(t, Linux)
	m.ServerStatus = func(context.Context, string) (server.Status, error) {
		return server.Status{}, rpc.NewError(rpc.CodeRefused, "no")
	}
	s, err := m.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s.ServerSocket.Answering || s.ServerSocket.Error != "refused: no" {
		t.Errorf("server.sock = %+v, want not answering", s.ServerSocket)
	}
}

func TestSystemdStateLoadState(t *testing.T) {
	m, runner := testManager(t, Linux)
	runner.reply("systemctl --user show --timestamp=utc atelier.service --property=LoadState,ActiveState,SubState,UnitFileState,MainPID,ActiveEnterTimestamp",
		"LoadState=not-found\nActiveState=inactive\nSubState=dead\nUnitFileState=", nil)
	got, err := m.Controller().State(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := (UnitState{State: "not-found", Detail: "dead"}); got != want {
		t.Errorf("State = %+v, want %+v", got, want)
	}
}

func TestLogsErrors(t *testing.T) {
	m, runner := testManager(t, Linux)
	runner.reply("journalctl --user --unit atelier.service --no-pager --lines 10", "", errors.New("journalctl: exit status 1"))
	rpcErr := assertCode(t, m.Logs(context.Background(), io.Discard, io.Discard, 10, false), rpc.CodeUnavailable)
	if !strings.Contains(rpcErr.Message, "loginctl enable-linger") {
		t.Errorf("message lacks the systemd hint: %s", rpcErr.Message)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := m.Logs(ctx, io.Discard, io.Discard, 10, false); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled logs = %v, want context.Canceled", err)
	}

	mac, runner := testManager(t, MacOS)
	if err := writeFile(mac.LogPath(), nil); err != nil {
		t.Fatal(err)
	}
	runner.reply("tail -n 10 -- "+mac.LogPath(), "", errors.New("tail: exit status 1"))
	assertCode(t, mac.Logs(context.Background(), io.Discard, io.Discard, 10, false), rpc.CodeUnavailable)
}

func TestStartStopLogsNeedNoServerPaths(t *testing.T) {
	for _, platform := range []Platform{Linux, MacOS} {
		m, err := New(Config{Platform: platform, Home: t.TempDir(), UID: 501, Runner: &fakeRunner{}})
		if err != nil {
			t.Fatalf("%s: New without server paths: %v", platform, err)
		}
		if err := writeFile(m.UnitPath(), []byte(marker)); err != nil {
			t.Fatal(err)
		}
		if err := m.Stop(context.Background()); err != nil {
			t.Errorf("%s: Stop: %v", platform, err)
		}
		if platform == Linux {
			if err := m.Logs(context.Background(), io.Discard, io.Discard, 5, false); err != nil {
				t.Errorf("Logs: %v", err)
			}
		}
		if _, err := m.Install(context.Background(), false); err == nil {
			t.Errorf("%s: Install ran without a binary or sockets", platform)
		}
		if _, err := m.Status(context.Background()); err == nil {
			t.Errorf("%s: Status ran without sockets", platform)
		}
	}
}

func TestRestart(t *testing.T) {
	m, runner := testManager(t, Linux)
	if err := m.Controller().Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([][]string{{"systemctl", "--user", "restart", "atelier.service"}}, runner.calls); diff != "" {
		t.Errorf("systemd calls (-want +got):\n%s", diff)
	}
	mac, macRunner := testManager(t, MacOS)
	if err := mac.Controller().Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	macRunner.reply(printCall, "state = running", nil)
	if err := mac.Controller().Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"launchctl", "print", "gui/501/dev.atelier.server"},
		{"launchctl", "bootstrap", "gui/501", mac.UnitPath()},
		{"launchctl", "print", "gui/501/dev.atelier.server"},
		{"launchctl", "kickstart", "-k", "gui/501/dev.atelier.server"},
	}
	if diff := cmp.Diff(want, macRunner.calls); diff != "" {
		t.Errorf("launchd calls (-want +got):\n%s", diff)
	}
}

func TestShellJoin(t *testing.T) {
	got := ShellJoin([]string{"tailscale", "serve", "--https=8443", "unix:/Users/me/Library/Application Support/it's.sock", "$HOME", ""})
	want := `tailscale serve --https=8443 'unix:/Users/me/Library/Application Support/it'\''s.sock' '$HOME' ''`
	if got != want {
		t.Errorf("ShellJoin = %s, want %s", got, want)
	}
}

func TestSystemdStateSince(t *testing.T) {
	m, runner := testManager(t, Linux)
	const call = "systemctl --user show --timestamp=utc atelier.service --property=LoadState,ActiveState,SubState,UnitFileState,MainPID,ActiveEnterTimestamp"
	for value, want := range map[string]time.Time{
		"Sun 2026-11-29 12:55:24 UTC": time.Date(2026, 11, 29, 12, 55, 24, 0, time.UTC),
		"":                            {},
		"n/a":                         {},
	} {
		runner.reply(call, "LoadState=loaded\nActiveState=active\nActiveEnterTimestamp="+value, nil)
		got, err := m.Controller().State(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if got.Since != want {
			t.Errorf("Since for %q = %v, want %v", value, got.Since, want)
		}
	}
}

// TestEndedContextIsNotUnavailable reports a call ctx ended as ctx's error,
// not as the service manager being unreachable.
func TestEndedContextIsNotUnavailable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	killed := errors.New("signal: killed")
	for _, platform := range []Platform{Linux, MacOS} {
		m, runner := testManager(t, platform)
		for _, call := range []string{
			"systemctl --user show --timestamp=utc atelier.service --property=LoadState,ActiveState,SubState,UnitFileState,MainPID,ActiveEnterTimestamp",
			"systemctl --user restart atelier.service",
			printCall,
		} {
			runner.reply(call, "", killed)
		}
		ctl := m.Controller()
		if _, err := ctl.State(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: State = %v, want the deadline", platform, err)
		}
		if err := ctl.Restart(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: Restart = %v, want the deadline", platform, err)
		}
	}
}

func TestSystemdNoBlockRestart(t *testing.T) {
	runner := &fakeRunner{}
	if err := (Systemd{Unit: "atelier.service", NoBlock: true, Runner: runner}).Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([][]string{{"systemctl", "--user", "--no-block", "restart", "atelier.service"}}, runner.calls); diff != "" {
		t.Errorf("calls (-want +got):\n%s", diff)
	}
}

// TestProgram runs the system's service tools from fixed system locations,
// whatever PATH holds, and leaves other programs to PATH.
func TestProgram(t *testing.T) {
	bin := t.TempDir()
	for _, name := range []string{"systemctl", "journalctl", "launchctl", "tail"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	// On a Mac with Tailscale.app it's the app's own command, whatever PATH
	// holds.
	ts := "tailscale"
	if _, err := os.Stat(tailscale.MacAppCommand); err == nil && runtime.GOOS == "darwin" {
		ts = tailscale.MacAppCommand
	}
	for name, want := range map[string][]string{
		"systemctl":  {"/usr/bin/systemctl", "/bin/systemctl"},
		"journalctl": {"/usr/bin/journalctl", "/bin/journalctl"},
		"tail":       {"/usr/bin/tail", "/bin/tail"},
		"launchctl":  {"/bin/launchctl"},
		"tailscale":  {ts},
	} {
		if got := Program(name); !slices.Contains(want, got) {
			t.Errorf("Program(%q) = %q, want one of %q", name, got, want)
		}
	}
}

func TestInstallRex(t *testing.T) {
	m, runner := testManager(t, Linux)
	path := filepath.Join(m.Home, ".config", "systemd", "user", "rex.service")
	if m.RexUnitPath() != path {
		t.Fatalf("RexUnitPath() = %q, want %q", m.RexUnitPath(), path)
	}
	if got, want := m.RexServeSocket(), "/run/user/501/rex-serve.sock"; got != want {
		t.Errorf("RexServeSocket() = %q, want %q", got, want)
	}

	// The unit the dotfiles tracked is replaced, and Rex restarted.
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("[Service]\nExecStart=/old/rex\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	changed, err := m.InstallRex(context.Background())
	if err != nil || !changed {
		t.Fatalf("InstallRex() = %v, %v, want a change", changed, err)
	}
	unit, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unit), "ExecStart=%h/.local/share/mise/installs/http-rex/latest/rex server run --extra-listen tailnet-serve://%t/rex-serve.sock\n") {
		t.Errorf("rex.service =\n%s", unit)
	}
	want := [][]string{
		{"systemctl", "--user", "daemon-reload"},
		{"systemctl", "--user", "enable", "rex.service"},
		{"systemctl", "--user", "restart", "rex.service"},
	}
	if diff := cmp.Diff(want, runner.calls); diff != "" {
		t.Errorf("calls (-want +got):\n%s", diff)
	}

	// Running it again leaves Rex's sessions alone.
	runner.calls = nil
	if changed, err := m.InstallRex(context.Background()); err != nil || changed {
		t.Fatalf("InstallRex() again = %v, %v, want no change", changed, err)
	}
	if diff := cmp.Diff([][]string{{"systemctl", "--user", "enable", "--now", "rex.service"}}, runner.calls); diff != "" {
		t.Errorf("calls again (-want +got):\n%s", diff)
	}
}

// TestInstallRexOnMacOS refuses: a Mac's Rex.app runs its own server.
func TestInstallRexOnMacOS(t *testing.T) {
	m, runner := testManager(t, MacOS)
	runner.calls = nil
	if _, err := m.InstallRex(context.Background()); rpc.AsError(err).Data.Code != rpc.CodeNotSupported {
		t.Errorf("InstallRex() = %v, want not_supported", err)
	}
	if len(runner.calls) != 0 {
		t.Errorf("ran %q", runner.calls)
	}
}

// TestEnsure installs the server only when its definition changed, unlike
// Install, which always restarts it. Otherwise it only enables and starts
// it, which puts back one that was disabled, and leaves a running one alone,
// whichever shell runs it.
func TestEnsure(t *testing.T) {
	for _, platform := range []Platform{Linux, MacOS} {
		t.Run(string(platform), func(t *testing.T) {
			m, runner := testManager(t, platform)
			restart := []string{"systemctl", "--user", "restart", "atelier.service"}
			enable := [][]string{{"systemctl", "--user", "enable", "--now", "atelier.service"}}
			if platform == MacOS {
				restart = []string{"launchctl", "bootstrap", "gui/501", m.UnitPath()}
				enable = [][]string{
					{"launchctl", "enable", "gui/501/dev.atelier.server"},
					{"launchctl", "print", "gui/501/dev.atelier.server"},
					{"launchctl", "bootstrap", "gui/501", m.UnitPath()},
				}
			}
			t.Setenv("PATH", "/one/bin")
			if changed, err := m.Ensure(context.Background()); err != nil || !changed {
				t.Fatalf("Ensure() = %v, %v, want an install", changed, err)
			}
			if !slices.ContainsFunc(runner.calls, func(c []string) bool { return slices.Equal(c, restart) }) {
				t.Errorf("calls = %q, want %q", runner.calls, restart)
			}

			// Unchanged, from another shell: only enabled and started.
			t.Setenv("PATH", "/another/bin:/usr/bin")
			runner.calls = nil
			if changed, err := m.Ensure(context.Background()); err != nil || changed {
				t.Fatalf("Ensure() again = %v, %v, want no change", changed, err)
			}
			if diff := cmp.Diff(enable, runner.calls); diff != "" {
				t.Errorf("calls again (-want +got):\n%s", diff)
			}

			// Changed: installed again.
			m.Binary = "/opt/atelier/new/atelier"
			runner.calls = nil
			if changed, err := m.Ensure(context.Background()); err != nil || !changed {
				t.Fatalf("Ensure() after a change = %v, %v, want an install", changed, err)
			}
			if data, _ := os.ReadFile(m.UnitPath()); !strings.Contains(string(data), "/opt/atelier/new/atelier") {
				t.Errorf("the definition wasn't replaced:\n%s", data)
			}
		})
	}
}

func TestServeStatus(t *testing.T) {
	m, runner := testManager(t, Linux)
	runner.reply(strings.Join(serveStatusCall, " "), `{"TCP":{"7297":{"HTTPS":true}},"Web":{"ws1.tailnet.ts.net:7297":{"Handlers":{"/":{"Proxy":"unix:/run/user/501/rex-serve.sock"}}}}}`, nil)
	if s := m.ServeStatus(context.Background(), "7297", "/run/user/501/rex-serve.sock"); !s.Configured || s.Target != "unix:/run/user/501/rex-serve.sock" {
		t.Errorf("ServeStatus(7297) = %+v", s)
	}
	if s := m.ServeStatus(context.Background(), "7297", "/elsewhere.sock"); s.Configured || s.Target == "" {
		t.Errorf("ServeStatus(7297) of another socket = %+v", s)
	}
	if s := m.ServeStatus(context.Background(), "8443", "/s/serve.sock"); s.Configured || s.Target != "" || s.HTTPSPort != "8443" {
		t.Errorf("ServeStatus(8443) = %+v, want nothing", s)
	}
}

// TestEnsureServe points a free port at a socket, as root with SudoServe,
// leaves one already pointing there, and refuses one pointing elsewhere.
func TestEnsureServe(t *testing.T) {
	m, runner := testManager(t, Linux)
	var sudo [][]string
	m.SudoServe = func(_ context.Context, args ...string) error {
		sudo = append(sudo, args)
		return nil
	}
	if changed, err := m.EnsureServe(context.Background(), "7297", "/run/user/501/rex-serve.sock"); err != nil || !changed {
		t.Fatalf("EnsureServe() = %v, %v", changed, err)
	}
	if diff := cmp.Diff([][]string{{"tailscale", "serve", "--bg", "--yes", "--https=7297", "unix:/run/user/501/rex-serve.sock"}}, sudo); diff != "" {
		t.Errorf("as root (-want +got):\n%s", diff)
	}
	runner.reply(strings.Join(serveStatusCall, " "), `{"TCP":{"7297":{"HTTPS":true}},"Web":{"ws1.tailnet.ts.net:7297":{"Handlers":{"/":{"Proxy":"unix:/run/user/501/rex-serve.sock"}}}}}`, nil)
	if changed, err := m.EnsureServe(context.Background(), "7297", "/run/user/501/rex-serve.sock"); err != nil || changed {
		t.Errorf("EnsureServe() again = %v, %v, want nothing done", changed, err)
	}
	if _, err := m.EnsureServe(context.Background(), "7297", "/elsewhere.sock"); rpc.AsError(err).Data.Code != rpc.CodeRefused {
		t.Errorf("EnsureServe() of a taken port = %v, want refused", err)
	}
	if len(sudo) != 1 {
		t.Errorf("ran as root %q", sudo)
	}
}

// TestRemoveOldServe turns off Tailscale Serve's :8443 only when it points
// at a serve.sock, as root with SudoServe.
func TestRemoveOldServe(t *testing.T) {
	for name, tc := range map[string]struct {
		target  string
		removed bool
		code    rpc.ErrorCode
	}{
		"nothing served":  {"", false, ""},
		"the old socket":  {"unix:/run/user/501/atelier/serve.sock", true, ""},
		"a moved socket":  {"unix:/tmp/elsewhere/serve.sock", true, ""},
		"another socket":  {"unix:/run/user/501/other.sock", false, rpc.CodeRefused},
		"another backend": {"http://127.0.0.1:9000", false, rpc.CodeRefused},
		// More than the old rule, or not HTTPS: someone else's, left alone.
		"another path too":  {`{"TCP":{"8443":{"HTTPS":true}},"Web":{"ws1.example.ts.net:8443":{"Handlers":{"/":{"Proxy":"unix:/run/user/501/atelier/serve.sock"},"/mine":{"Proxy":"http://127.0.0.1:9000"}}}}}`, false, rpc.CodeRefused},
		"another path only": {`{"TCP":{"8443":{"HTTPS":true}},"Web":{"ws1.example.ts.net:8443":{"Handlers":{"/mine":{"Proxy":"unix:/run/user/501/atelier/serve.sock"}}}}}`, false, rpc.CodeRefused},
		"a TCP forward":     {`{"TCP":{"8443":{"TCPForward":"127.0.0.1:9000"}}}`, false, rpc.CodeRefused},
		"plain HTTP":        {`{"TCP":{"8443":{"HTTP":true}},"Web":{"ws1.example.ts.net:8443":{"Handlers":{"/":{"Proxy":"unix:/run/user/501/atelier/serve.sock"}}}}}`, false, rpc.CodeRefused},
	} {
		t.Run(name, func(t *testing.T) {
			m, runner := testManager(t, Linux)
			var sudo [][]string
			m.SudoServe = func(_ context.Context, args ...string) error {
				sudo = append(sudo, args)
				return nil
			}
			switch {
			case strings.HasPrefix(tc.target, "{"):
				runner.reply(strings.Join(serveStatusCall, " "), tc.target, nil)
			case tc.target != "":
				runner.reply(strings.Join(serveStatusCall, " "), serveStatus(tc.target), nil)
			}
			removed, note, err := m.RemoveOldServe(context.Background(), "atelier setup")
			if removed != tc.removed || note != "" {
				t.Errorf("RemoveOldServe() = %v, %q, %v; want %v", removed, note, err, tc.removed)
			}
			if tc.code == "" && err != nil || tc.code != "" && rpc.AsError(err).Data.Code != tc.code {
				t.Errorf("err = %v, want %q", err, tc.code)
			}
			if tc.code != "" && !strings.Contains(err.Error(), "atelier setup") {
				t.Errorf("err = %v, doesn't say to run setup again", err)
			}
			var want [][]string
			if tc.removed {
				want = [][]string{{"tailscale", "serve", "--https=8443", "off"}}
			}
			if diff := cmp.Diff(want, sudo); diff != "" {
				t.Errorf("as root (-want +got):\n%s", diff)
			}
		})
	}
}
