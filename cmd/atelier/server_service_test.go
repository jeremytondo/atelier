package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/service"
)

// fakeRunner stands in for systemctl, launchctl, journalctl, tail and
// tailscale: it records what it's asked to run, answers the command lines
// in reply, and fails those in fail.
type fakeRunner struct {
	calls [][]string
	reply map[string]string
	fail  map[string]error
}

func (f *fakeRunner) Output(_ context.Context, name string, args ...string) (string, error) {
	call := append([]string{name}, args...)
	f.calls = append(f.calls, call)
	if strings.Join(call, " ") == "launchctl print gui/501/dev.atelier.server" {
		return "", errors.New("Could not find service")
	}
	return f.reply[strings.Join(call, " ")], f.fail[strings.Join(call, " ")]
}

// oldServe is a Tailscale Serve config whose :8443 points at the serve.sock
// next to cfg's server.sock, as earlier versions set it up.
func oldServe(cfg service.Config) string {
	return `{"TCP":{"8443":{"HTTPS":true}},"Web":{"host.example.ts.net:8443":{"Handlers":{"/":{"Proxy":"unix:` + filepath.Join(filepath.Dir(cfg.Socket), "serve.sock") + `"}}}}}`
}

func (f *fakeRunner) Run(ctx context.Context, _, _ io.Writer, name string, args ...string) error {
	_, err := f.Output(ctx, name, args...)
	return err
}

// fakeService points the service commands at a fake runner and a temporary
// home on platform.
func fakeService(t *testing.T, platform service.Platform) (*fakeRunner, service.Config) {
	t.Helper()
	runner := &fakeRunner{reply: map[string]string{}, fail: map[string]error{}}
	home := t.TempDir()
	cfg := service.Config{
		Platform: platform,
		Home:     home,
		UID:      501,
		Binary:   "/usr/local/bin/atelier",
		Socket:   filepath.Join(home, "sock", "server.sock"),
		Runner:   runner,
		ServerStatus: func(_ context.Context, path string) (server.Status, error) {
			return server.Status{Listeners: []server.ListenerInfo{
				{Endpoint: "unix://" + path, Admission: server.PeerCredentials, Primary: true},
				{Endpoint: "tailnet://:8443", Admission: server.TailscaleOwner, Addresses: []string{"100.64.0.1:8443"}},
			}}, nil
		},
	}
	saved := serviceConfig
	t.Cleanup(func() { serviceConfig = saved })
	serviceConfig = func(bool) (service.Config, error) { return cfg, nil }
	return runner, cfg
}

func TestServerInstallJSON(t *testing.T) {
	for _, platform := range []service.Platform{service.Linux, service.MacOS} {
		t.Run(string(platform), func(t *testing.T) {
			runner, cfg := fakeService(t, platform)
			runner.reply["tailscale serve status --json"] = oldServe(cfg)
			stdout, stderr, code := cli(t, "", "server", "install", "--json")
			if code != 0 {
				t.Fatalf("install exited %d\n%s", code, stderr)
			}
			var result service.InstallResult
			oneLine(t, stdout, &result)
			if result.Platform != platform || !result.ServeRemoved {
				t.Errorf("result = %+v", result)
			}
			want := []string{"tailscale", "serve", "--https=8443", "off"}
			if !slices.ContainsFunc(runner.calls, func(call []string) bool { return slices.Equal(call, want) }) {
				t.Errorf("calls = %q, want %q", runner.calls, want)
			}
		})
	}
}

func TestServerInstallNoServe(t *testing.T) {
	runner, _ := fakeService(t, service.Linux)
	stdout, stderr, code := cli(t, "", "server", "install", "--no-serve")
	if code != 0 {
		t.Fatalf("install exited %d\n%s", code, stderr)
	}
	if !strings.Contains(stdout, "Serve left alone (--no-serve)") {
		t.Errorf("output doesn't say Tailscale was left alone:\n%s", stdout)
	}
	for _, call := range runner.calls {
		if call[0] == "tailscale" {
			t.Errorf("ran %q", call)
		}
	}
}

func TestServerInstallTailscaleOperator(t *testing.T) {
	runner, cfg := fakeService(t, service.MacOS)
	runner.reply["tailscale serve status --json"] = oldServe(cfg)
	runner.fail["tailscale serve --https=8443 off"] = errors.New("tailscale serve: Access denied: serve config denied")
	_, stderr, code := cli(t, "", "server", "install", "--json")
	if code != 5 {
		t.Fatalf("exit %d, want 5\n%s", code, stderr)
	}
	var report struct{ Error *rpc.Error }
	oneLine(t, stderr, &report)
	if report.Error.Data.Code != rpc.CodeRefused || !strings.Contains(report.Error.Message, "sudo tailscale set --operator=$USER") {
		t.Errorf("error = %+v", report.Error)
	}
}

func TestServerServiceCommandErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		exit int
	}{
		"--endpoint":            {[]string{"--endpoint", "ws1", "server", "status"}, 2},
		"-S after":              {[]string{"server", "install", "--endpoint", "ws1"}, 2},
		"-S run":                {[]string{"server", "run", "--endpoint", "ws1"}, 2},
		"unknown subcommand":    {[]string{"server", "nope"}, 2},
		"extra argument":        {[]string{"server", "status", "nope"}, 2},
		"logs --json":           {[]string{"server", "logs", "--json"}, 2},
		"start not installed":   {[]string{"server", "start"}, 3},
		"restart not installed": {[]string{"server", "restart", "--json"}, 3},
		"stop not installed":    {[]string{"server", "stop", "--json"}, 3},
		"unknown flag":          {[]string{"server", "install", "--nope"}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			runner, _ := fakeService(t, service.Linux)
			_, stderr, code := cli(t, "", tc.args...)
			if code != tc.exit {
				t.Fatalf("exit %d, want %d\n%s", code, tc.exit, stderr)
			}
			if len(runner.calls) != 0 {
				t.Errorf("ran %q", runner.calls)
			}
		})
	}
}

func TestServerLifecycle(t *testing.T) {
	runner, _ := fakeService(t, service.Linux)
	for _, args := range [][]string{
		{"server", "install"},
		{"server", "stop"},
		{"server", "start", "--json"},
		{"server", "restart"},
		{"server", "logs", "-n", "5", "-f"},
		{"server", "uninstall", "--json"},
	} {
		if _, stderr, code := cli(t, "", args...); code != 0 {
			t.Fatalf("%q exited %d\n%s", args, code, stderr)
		}
	}
	var got []string
	for _, call := range runner.calls {
		got = append(got, strings.Join(call, " "))
	}
	want := []string{
		"tailscale serve status --json",
		"systemctl --user daemon-reload",
		"systemctl --user enable atelier.service",
		"systemctl --user restart atelier.service",
		"systemctl --user stop atelier.service",
		"systemctl --user start atelier.service",
		"systemctl --user restart atelier.service",
		"journalctl --user --unit atelier.service --no-pager --lines 5 --follow",
		"tailscale serve status --json",
		"systemctl --user disable --now atelier.service",
		"systemctl --user daemon-reload",
	}
	if !slices.Equal(got, want) {
		t.Errorf("calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestServerStatus(t *testing.T) {
	for _, platform := range []service.Platform{service.Linux, service.MacOS} {
		t.Run(string(platform), func(t *testing.T) {
			fakeService(t, platform)
			stdout, stderr, code := cli(t, "", "server", "status")
			if code != 0 {
				t.Fatalf("status exited %d\n%s", code, stderr)
			}
			for _, want := range []string{"Service", "server.sock  answering", "Tailnet      listening at 100.64.0.1:8443"} {
				if !strings.Contains(stdout, want) {
					t.Errorf("status lacks %q:\n%s", want, stdout)
				}
			}
			stdout, _, code = cli(t, "", "server", "status", "--json")
			if code != 0 {
				t.Fatalf("status --json exited %d", code)
			}
			var s service.Status
			if oneLine(t, stdout, &s); s.Platform != platform || !s.ServerSocket.Answering || !slices.Equal(s.Tailnet.Addresses, []string{"100.64.0.1:8443"}) {
				t.Errorf("status --json = %s", stdout)
			}
		})
	}
}

func TestServerUninstallNoServe(t *testing.T) {
	runner, _ := fakeService(t, service.Linux)
	if _, stderr, code := cli(t, "", "server", "install", "--no-serve"); code != 0 {
		t.Fatalf("install exited %d\n%s", code, stderr)
	}
	runner.calls = nil
	if _, stderr, code := cli(t, "", "server", "uninstall", "--no-serve"); code != 0 {
		t.Fatalf("uninstall exited %d\n%s", code, stderr)
	}
	for _, call := range runner.calls {
		if call[0] == "tailscale" {
			t.Errorf("ran %q", call)
		}
	}
}

// Logs, start and stop don't need the socket paths, so they work without
// $XDG_RUNTIME_DIR; install and status do.
func TestServerCommandsWithoutRuntimeDir(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux uses XDG_RUNTIME_DIR")
	}
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("ATELIER_SOCKET", "")
	t.Setenv("ATELIER_SERVER", "")
	for _, args := range [][]string{{"whoami", "--json"}, {"server", "status", "--json"}, {"server", "run", "--json"}} {
		_, stderr, code := cli(t, "", args...)
		var report struct{ Error *rpc.Error }
		oneLine(t, stderr, &report)
		if code != 7 || report.Error.Data.Code != rpc.CodeUnavailable || !strings.Contains(report.Error.Message, "XDG_RUNTIME_DIR") {
			t.Errorf("%q = exit %d, %s; want exit 7, unavailable naming XDG_RUNTIME_DIR", args, code, stderr)
		}
	}
}

func TestServiceConfigWithoutRuntimeDir(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("ATELIER_SOCKET", "")
	cfg, err := defaultServiceConfig(false)
	if err != nil {
		t.Fatalf("defaultServiceConfig(false): %v", err)
	}
	if cfg.Socket != "" || cfg.Binary != "" {
		t.Errorf("resolved server paths: %+v", cfg)
	}
	if _, err := service.New(cfg); err != nil {
		t.Errorf("New: %v", err)
	}
	if runtime.GOOS == "linux" {
		if _, err := defaultServiceConfig(true); err == nil {
			t.Error("defaultServiceConfig(true) succeeded without XDG_RUNTIME_DIR")
		}
	}
}

// On a Mac whose Atelier.app carries the server's agent, install only turns
// off an old Tailscale Serve :8443, and says the app runs the server.
func TestServerInstallBesideApp(t *testing.T) {
	runner, cfg := fakeService(t, service.MacOS)
	cfg.AppPath = filepath.Join(t.TempDir(), "Atelier.app")
	agent := filepath.Join(cfg.AppPath, service.AppAgentPath)
	if err := os.MkdirAll(filepath.Dir(agent), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agent, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	serviceConfig = func(bool) (service.Config, error) { return cfg, nil }
	runner.reply["tailscale serve status --json"] = oldServe(cfg)

	stdout, stderr, code := cli(t, "", "server", "install")
	if code != 0 {
		t.Fatalf("install exited %d\n%s", code, stderr)
	}
	for _, want := range []string{"Server     run by Atelier.app, " + agent, "Tailscale  turned off Serve's :8443, which pointed at serve.sock"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, stdout)
		}
	}
	for _, call := range runner.calls {
		if call[0] == "launchctl" {
			t.Errorf("ran %q", call)
		}
	}

	stdout, stderr, code = cli(t, "", "server", "status")
	if code != 0 {
		t.Fatalf("status exited %d\n%s", code, stderr)
	}
	if !strings.Contains(stdout, "Installed    by Atelier.app, "+agent) {
		t.Errorf("status doesn't name the app's agent:\n%s", stdout)
	}
}

// server run --log sends the process's own stdout and stderr to the log,
// so it's tried in a child process of this test.
func TestAppendOutputTo(t *testing.T) {
	if path := os.Getenv("ATELIER_TEST_LOG"); path != "" {
		if err := appendOutputTo(path); err != nil {
			t.Fatal(err)
		}
		os.Stdout.WriteString("to stdout\n")
		os.Stderr.WriteString("to stderr\n")
		os.Exit(0)
	}
	path := filepath.Join(t.TempDir(), "Logs", "server.log")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("earlier\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	child := exec.Command(os.Args[0], "-test.run=^TestAppendOutputTo$")
	child.Env = append(os.Environ(), "ATELIER_TEST_LOG="+path)
	if out, err := child.CombinedOutput(); err != nil || len(out) != 0 {
		t.Fatalf("child: %v, wrote %q outside the log", err, out)
	}
	if got, _ := os.ReadFile(path); string(got) != "earlier\nto stdout\nto stderr\n" {
		t.Errorf("log = %q", got)
	}
}

// When the log can't be opened, the server says so and keeps to stderr.
func TestServerRunLogFallsBackToStderr(t *testing.T) {
	_, cfg := fakeService(t, service.MacOS)
	// A file where the log's folder should be.
	if err := os.WriteFile(filepath.Join(cfg.Home, "Library"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	logToService(&stderr)
	if !strings.Contains(stderr.String(), "logging to stderr") {
		t.Errorf("stderr = %q", stderr.String())
	}
}

func TestRestartBundledServerOffline(t *testing.T) {
	runner, cfg := fakeService(t, service.MacOS)
	cfg.AppPath = filepath.Join(cfg.Home, "Atelier.app")
	path := filepath.Join(cfg.AppPath, service.AppAgentPath)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	serviceConfig = func(server bool) (service.Config, error) {
		if server {
			t.Fatal("restart requested a socket")
		}
		return cfg, nil
	}
	out, errOut, code := cli(t, "", "server", "restart", "--json")
	var action serviceAction
	oneLine(t, out, &action)
	if code != 0 || errOut != "" || action != (serviceAction{service.Label, "restarted"}) ||
		len(runner.calls) != 1 || strings.Join(runner.calls[0], " ") != "launchctl kickstart -k gui/501/dev.atelier.server" {
		t.Fatalf("restart = %d, %s %s, ran %v", code, out, errOut, runner.calls)
	}
}
