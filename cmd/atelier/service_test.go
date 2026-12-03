package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/service"
)

// fakeRunner stands in for systemctl, launchctl, journalctl, tail and
// tailscale: it records what it's asked to run, and fails the command lines
// in fail.
type fakeRunner struct {
	calls [][]string
	fail  map[string]error
}

func (f *fakeRunner) Output(_ context.Context, name string, args ...string) (string, error) {
	call := append([]string{name}, args...)
	f.calls = append(f.calls, call)
	if strings.Join(call, " ") == "launchctl print gui/501/dev.atelier.server" {
		return "", errors.New("Could not find service")
	}
	return "", f.fail[strings.Join(call, " ")]
}

func (f *fakeRunner) Run(ctx context.Context, _, _ io.Writer, name string, args ...string) error {
	_, err := f.Output(ctx, name, args...)
	return err
}

// fakeService points the service commands at a fake runner and a temporary
// home on platform.
func fakeService(t *testing.T, platform service.Platform) (*fakeRunner, service.Config) {
	t.Helper()
	runner := &fakeRunner{fail: map[string]error{}}
	home := t.TempDir()
	cfg := service.Config{
		Platform:    platform,
		Home:        home,
		UID:         501,
		Binary:      "/usr/local/bin/atelier",
		Socket:      filepath.Join(home, "sock", "server.sock"),
		ServeSocket: filepath.Join(home, "sock", "serve.sock"),
		Runner:      runner,
		Ping:        func(context.Context, string) error { return nil },
	}
	saved := serviceConfig
	t.Cleanup(func() { serviceConfig = saved })
	serviceConfig = func(bool) (service.Config, error) { return cfg, nil }
	return runner, cfg
}

func runCLI(args ...string) (stdout, stderr string, err error) {
	var out, errOut strings.Builder
	err = run(context.Background(), args, strings.NewReader(""), &out, &errOut)
	return out.String(), errOut.String(), err
}

func TestServerInstallJSON(t *testing.T) {
	for _, platform := range []service.Platform{service.Linux, service.MacOS} {
		t.Run(string(platform), func(t *testing.T) {
			runner, cfg := fakeService(t, platform)
			stdout, stderr, err := runCLI("server", "install", "--json")
			if err != nil {
				t.Fatalf("install: %v\n%s", err, stderr)
			}
			var result service.InstallResult
			if err := json.Unmarshal([]byte(stdout), &result); err != nil {
				t.Fatalf("output isn't an install result: %v\n%s", err, stdout)
			}
			if result.Platform != platform || result.Serve == nil || result.Serve.Target != "unix:"+cfg.ServeSocket || result.Serve.HTTPSPort != "8443" {
				t.Errorf("result = %+v", result)
			}
			want := []string{"tailscale", "serve", "--bg", "--yes", "--https=8443", "unix:" + cfg.ServeSocket}
			if last := runner.calls[len(runner.calls)-1]; !slices.Equal(last, want) {
				t.Errorf("last call = %q, want %q", last, want)
			}
		})
	}
}

func TestServerInstallNoServe(t *testing.T) {
	runner, _ := fakeService(t, service.Linux)
	stdout, stderr, err := runCLI("server", "install", "--no-serve")
	if err != nil {
		t.Fatalf("install: %v\n%s", err, stderr)
	}
	if !strings.Contains(stdout, "skipped (--no-serve)") {
		t.Errorf("output doesn't say Tailscale was skipped:\n%s", stdout)
	}
	for _, call := range runner.calls {
		if call[0] == "tailscale" {
			t.Errorf("ran %q", call)
		}
	}
}

func TestServerInstallTailscaleOperator(t *testing.T) {
	runner, cfg := fakeService(t, service.MacOS)
	runner.fail["tailscale serve --bg --yes --https=8443 unix:"+cfg.ServeSocket] = errors.New("tailscale serve: Access denied: serve config denied")
	_, stderr, err := runCLI("server", "install", "--json")
	var exit exitError
	if !errors.As(err, &exit) || exit.code != 5 {
		t.Fatalf("err = %v, want exit 5", err)
	}
	var report struct{ Error *rpc.Error }
	if err := json.Unmarshal([]byte(stderr), &report); err != nil {
		t.Fatalf("stderr isn't a JSON error: %v\n%s", err, stderr)
	}
	if report.Error.Data.Code != rpc.CodeRefused || !strings.Contains(report.Error.Message, "sudo tailscale set --operator=$USER") {
		t.Errorf("error = %+v", report.Error)
	}
}

func TestServerServiceCommandErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		exit int
	}{
		"-H":                  {[]string{"-H", "ws1", "server", "status"}, 2},
		"logs --json":         {[]string{"server", "logs", "--json"}, 2},
		"start not installed": {[]string{"server", "start"}, 3},
		"stop not installed":  {[]string{"server", "stop", "--json"}, 3},
		"unknown flag":        {[]string{"server", "install", "--nope"}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			runner, _ := fakeService(t, service.Linux)
			_, stderr, err := runCLI(tc.args...)
			var exit exitError
			if !errors.As(err, &exit) || exit.code != tc.exit {
				t.Fatalf("err = %v, want exit %d\n%s", err, tc.exit, stderr)
			}
			if len(runner.calls) != 0 {
				t.Errorf("ran %q", runner.calls)
			}
		})
	}
}

func TestServerLifecycle(t *testing.T) {
	runner, cfg := fakeService(t, service.Linux)
	for _, args := range [][]string{
		{"server", "install"},
		{"server", "stop"},
		{"server", "start", "--json"},
		{"server", "logs", "-n", "5", "-f"},
		{"server", "uninstall", "--json"},
	} {
		if _, stderr, err := runCLI(args...); err != nil {
			t.Fatalf("%q: %v\n%s", args, err, stderr)
		}
	}
	var got []string
	for _, call := range runner.calls {
		got = append(got, strings.Join(call, " "))
	}
	want := []string{
		"systemctl --user daemon-reload",
		"systemctl --user enable atelier.service",
		"systemctl --user restart atelier.service",
		"tailscale serve --bg --yes --https=8443 unix:" + cfg.ServeSocket,
		"systemctl --user stop atelier.service",
		"systemctl --user start atelier.service",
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
			stdout, stderr, err := runCLI("server", "status")
			if err != nil {
				t.Fatalf("status: %v\n%s", err, stderr)
			}
			for _, want := range []string{"Service", "server.sock  answering", "serve.sock   answering", "Tailscale    not serving :8443"} {
				if !strings.Contains(stdout, want) {
					t.Errorf("status lacks %q:\n%s", want, stdout)
				}
			}
			stdout, _, err = runCLI("server", "status", "--json")
			if err != nil {
				t.Fatal(err)
			}
			var s service.Status
			if err := json.Unmarshal([]byte(stdout), &s); err != nil || s.Platform != platform || !s.ServerSocket.Answering {
				t.Errorf("status --json = %s (%v)", stdout, err)
			}
		})
	}
}

func TestServerUninstallNoServe(t *testing.T) {
	runner, _ := fakeService(t, service.Linux)
	if _, stderr, err := runCLI("server", "install", "--no-serve"); err != nil {
		t.Fatalf("install: %v\n%s", err, stderr)
	}
	runner.calls = nil
	if _, stderr, err := runCLI("server", "uninstall", "--no-serve"); err != nil {
		t.Fatalf("uninstall: %v\n%s", err, stderr)
	}
	for _, call := range runner.calls {
		if call[0] == "tailscale" {
			t.Errorf("ran %q", call)
		}
	}
}

// Logs, start and stop don't need the socket paths, so they work without
// $XDG_RUNTIME_DIR; install and status do.
func TestServiceConfigWithoutRuntimeDir(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("ATELIER_SOCKET", "")
	t.Setenv("ATELIER_SERVE_SOCKET", "")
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
