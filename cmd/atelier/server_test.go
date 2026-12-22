package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/service"
	"github.com/jeremytondo/atelier/internal/testutil"
)

func TestServerRunShutsDownCleanly(t *testing.T) {
	sockets := testutil.SocketDir(t)
	home := skillHome(t)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("ATELIER_SOCKET", filepath.Join(sockets, "server.sock"))

	// A context that's already done starts the server, then shuts it down.
	// The fleet would read the real Tailscale's status, so it's off.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var stdout, stderr strings.Builder
	if err := run(ctx, []string{"server", "run", "--fleet=false"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("server run: %v\n%s", err, stderr.String())
	}
	for _, want := range []string{"server.sock", "shutting down"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("log doesn't mention %q:\n%s", want, stderr.String())
		}
	}
	if _, err := os.Lstat(filepath.Join(sockets, "server.sock")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("server.sock remains after shutdown: %v", err)
	}
}

func TestServerRefreshesSharedSkill(t *testing.T) {
	home := skillHome(t)
	t.Setenv("ATELIER_SOCKET", filepath.Join(testutil.SocketDir(t), "server.sock"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	codex := filepath.Join(home, ".codex", "skills", "atelier")
	claude := filepath.Join(home, ".claude", "skills", "atelier")
	for _, dir := range []string{codex, filepath.Dir(claude)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(codex, claude); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(codex, "SKILL.md")
	old := skillMarker + "\nold launcher\n"
	if err := os.WriteFile(path, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ flag, want string }{
		{"--local-only", old},
		{"--fleet=false", skillFile},
	} {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var stdout, stderr strings.Builder
		if err := run(ctx, []string{"server", "run", tc.flag}, strings.NewReader(""), &stdout, &stderr); err != nil {
			t.Fatalf("%s: %v\n%s", tc.flag, err, stderr.String())
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != tc.want {
			t.Errorf("%s: launcher = %q, %v", tc.flag, got, err)
		}
		if dest, err := os.Readlink(claude); err != nil || dest != codex {
			t.Errorf("%s: skill link = %q, %v", tc.flag, dest, err)
		}
	}
}

// TestMacDevServer runs the real development launcher against the compiled
// core and a stand-in app. A development session must never attach to an
// inherited server, open a peer listener or leave its server behind.
func TestMacDevServer(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	mac := filepath.Join(root, "mac")
	script := filepath.Join(mac, "scripts", "dev.sh")
	app := filepath.Join(mac, ".build", "xcode", "Build", "Products", "Debug", "Atelier.app", "Contents", "MacOS", "Atelier")
	for _, dir := range []string{bin, filepath.Dir(script), filepath.Dir(app)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// Give probes no path to real services or developer tools.
	for _, name := range []string{"bash", "dirname", "mktemp", "sleep", "rm"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	core := testCLI(t)
	if err := os.Symlink(core, filepath.Join(bin, "atelier")); err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile("../../mac/scripts/dev.sh")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, source, 0o700); err != nil {
		t.Fatal(err)
	}
	const standIn = `#!/bin/bash
set -eu
atelier --endpoint "unix://$ATELIER_SOCKET" status --json > "$HOME/status"
exit "$APP_EXIT"
`
	if err := os.WriteFile(app, []byte(standIn), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, exit := range []int{0, 23} {
		home := t.TempDir()
		cmd := exec.Command(script)
		cmd.Env = []string{"HOME=" + home, "PATH=" + bin, "ATELIER_SOCKET=" + filepath.Join(home, "existing.sock"), "ATELIER_HOST=old", "ATELIER_SERVER=peer", fmt.Sprintf("APP_EXIT=%d", exit)}
		out, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != exit {
			t.Fatalf("development launch: %s %v", out, err)
		}
		b, err := os.ReadFile(filepath.Join(home, "status"))
		if err != nil {
			t.Fatal(err)
		}
		var status server.Status
		if json.Unmarshal(hostRow(t, string(b))["server"], &status) != nil || slices.Contains(status.Capabilities, "fleet") || len(status.Listeners) != 1 || status.Listeners[0].Admission != "peer_credentials" {
			t.Fatalf("development server: %s", b)
		}
		// Report this server through the service CLI without probing the
		// machine's real service manager or tailnet.
		_, cfg := fakeService(t, service.MacOS)
		cfg.ServerStatus = func(context.Context, string) (server.Status, error) { return status, nil }
		serviceConfig = func(bool) (service.Config, error) { return cfg, nil }
		output, stderr, code := cli(t, "", "server", "status", "--json")
		var report service.Status
		oneLine(t, output, &report)
		if code != 0 || !strings.Contains(report.Tailnet.Problem, "--local-only") {
			t.Fatalf("development service status: %s %s", output, stderr)
		}
		endpoint := status.Listeners[0].Endpoint
		if !strings.HasPrefix(endpoint, "unix:///tmp/atelier-dev.") || !strings.Contains(string(out), endpoint) {
			t.Fatalf("wrong socket %q: %s", endpoint, out)
		}
		if _, err := os.Stat(filepath.Dir(strings.TrimPrefix(endpoint, "unix://"))); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("development directory remains: %v", err)
		}
	}
}
