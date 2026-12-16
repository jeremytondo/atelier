package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/service"
	"github.com/jeremytondo/atelier/internal/serviceapi"
)

// fakeSystemd answers systemctl and journalctl for three running units. It
// never runs a program.
type fakeSystemd struct {
	mu    sync.Mutex
	calls []string
	// unreadable makes reading rex's state fail once it's restarted.
	unreadable bool
}

func (f *fakeSystemd) Output(_ context.Context, name string, args ...string) (string, error) {
	call := strings.Join(append([]string{name}, args...), " ")
	f.mu.Lock()
	f.calls = append(f.calls, call)
	unreadable := f.unreadable && slices.Contains(f.calls, "systemctl --user restart rex.service")
	f.mu.Unlock()
	switch {
	case unreadable && strings.Contains(call, " rex.service "):
		return "", fmt.Errorf("%s: Failed to connect to bus", call)
	case strings.HasPrefix(call, "systemctl --user show ") && strings.Contains(call, " atelier.service "):
		// atelier's service runs this server.
		return fmt.Sprintf("LoadState=loaded\nActiveState=active\nSubState=running\nUnitFileState=enabled\nMainPID=%d\nActiveEnterTimestamp=", os.Getpid()), nil
	case strings.HasPrefix(call, "systemctl --user show "):
		return "LoadState=loaded\nActiveState=active\nSubState=running\nUnitFileState=enabled\nMainPID=4242\nActiveEnterTimestamp=", nil
	case call == "systemctl --user restart rex.service":
		return "", nil
	}
	return "", fmt.Errorf("%s ran", call)
}

func (f *fakeSystemd) Run(_ context.Context, stdout, _ io.Writer, name string, args ...string) error {
	fmt.Fprintf(stdout, "%s %s\n", name, strings.Join(args, " "))
	return nil
}

func TestServiceCommands(t *testing.T) {
	ts := startServer(t)
	runner := &fakeSystemd{}
	notRunning := func(context.Context) (string, error) { return "", errors.New("not running") }
	serviceapi.Register(ts.Server, serviceapi.Config{
		Platform: service.Linux, Home: t.TempDir(), T3Home: t.TempDir(), UID: new(1000), Runner: runner, SelfRestartDelay: time.Hour,
		Versions: serviceapi.VersionProbes{Rex: notRunning, T3: notRunning, Build: func() string { return "v0.5.0" }},
	})
	host := "unix://" + ts.Socket

	stdout, stderr, code := cli(t, "", "--endpoint", host, "service", "list")
	if code != 0 || !strings.Contains(stdout, "t3code.service") || !strings.Contains(stdout, "4242") {
		t.Errorf("service list = %d %q %q", code, stdout, stderr)
	}
	// Each service's versions sit beside its state; unknowns show as -.
	if lines := strings.Split(stdout, "\n"); !strings.Contains(lines[0], "RUNNING") || !strings.Contains(lines[0], "NEEDS") ||
		!strings.Contains(strings.Join(strings.Fields(lines[1]), " "), "v0.5.0 - stable -") {
		t.Errorf("service list's versions = %q", stdout)
	}
	// Only t3 has a repair; asking for another's runs nothing.
	if _, stderr, code := cli(t, "", "--endpoint", host, "service", "repair", "rex"); code != exitCode(rpc.CodeBadRequest) || !strings.Contains(stderr, "t3") {
		t.Errorf("service repair rex = %d %q, want bad_request", code, stderr)
	}
	stdout, stderr, code = cli(t, "", "--endpoint", host, "service", "restart", "rex")
	if code != 0 || stdout != "Restarted rex.service: active (pid 4242)\n" {
		t.Errorf("service restart rex = %d %q %q", code, stdout, stderr)
	}
	if _, stderr, code = cli(t, "", "--endpoint", host, "service", "restart", "sshd"); code != exitCode(rpc.CodeBadRequest) {
		t.Errorf("service restart sshd = %d %q, want bad_request", code, stderr)
	}
	// Restarting the server says so on stdout, or prints only the job with
	// --json.
	stdout, stderr, code = cli(t, "", "--endpoint", host, "--json", "service", "restart", "atelier", "--no-wait")
	var snap struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal([]byte(stdout), &snap); code != 0 || err != nil || snap.JobID == "" {
		t.Errorf("service restart atelier --json = %d %q %q", code, stdout, stderr)
	}
	if _, stderr, code = cli(t, "", "--endpoint", host, "job", "cancel", snap.JobID); code != 0 {
		t.Errorf("job cancel = %d %q", code, stderr)
	}
	t.Setenv("ATELIER_SOCKET", ts.Socket)
	stdout, stderr, code = cli(t, "", "--host", "@self", "service", "restart", "atelier", "--no-wait")
	if code != 0 || !strings.HasPrefix(stdout, "Accepted service.restart as job job_") || strings.Contains(stdout, "{") || stderr != "" ||
		!strings.Contains(stdout, "atelier --host @self job wait ") {
		t.Errorf("service restart atelier = %d %q %q", code, stdout, stderr)
	}
	runner.mu.Lock()
	runner.unreadable, runner.calls = true, nil
	runner.mu.Unlock()
	stdout, stderr, code = cli(t, "", "--endpoint", host, "service", "restart", "rex")
	if code != 0 || !strings.HasPrefix(stdout, "Restarted rex.service: unknown: ") || !strings.Contains(stdout, "Failed to connect to bus") {
		t.Errorf("service restart rex, unreadable after = %d %q %q", code, stdout, stderr)
	}
	stdout, stderr, code = cli(t, "", "--endpoint", host, "service", "logs", "rex", "--lines=5")
	if code != 0 || stdout != "journalctl --user --unit rex.service --no-pager --lines 5\n" {
		t.Errorf("service logs rex = %d %q %q", code, stdout, stderr)
	}
}

func TestServiceHelpAndCompletion(t *testing.T) {
	t.Setenv("ATELIER_SERVER", "unix://"+t.TempDir()+"/missing.sock")
	for _, tc := range []struct {
		args          []string
		want, exclude string
	}{
		{[]string{"service", "logs", "--help"}, "logs NAME [--lines INTEGER] [--follow]", "name=atelier"},
		{[]string{"help", "service", "repair"}, "t3", "rex"},
		{[]string{"service", "restart", "--help"}, "--force", "force=true"},
		{[]string{"__completeNoDesc", "service", "restart", "r"}, "rex\n", "t3"},
		{[]string{"__complete", "service", "repair", ""}, "t3\n", "rex"},
		{[]string{"__complete", "service", "restart", "atelier", "--for"}, "--force", "--follow"},
		{[]string{"__complete", "service", "logs", "rex", "--lin"}, "--lines", "--force"},
		{[]string{"__complete", "service", "logs", ""}, "\n", "follow="},
		{[]string{"__completeNoDesc", "service", "logs", "-f"}, "-f\n", "--follow"},
		{[]string{"__complete", "service", "restart", "--force=true", ""}, "atelier\n", "rex"},
	} {
		out, stderr, code := cli(t, "", tc.args...)
		if code != 0 || !strings.Contains(out, tc.want) || strings.Contains(out, tc.exclude) {
			t.Errorf("%v: exit %d stdout %q stderr %q", tc.args, code, out, stderr)
		}
	}
}

func TestServiceListCoverage(t *testing.T) {
	for _, state := range []string{"unknown", "unsupported"} {
		ts := startServer(t)
		serveList(ts, serviceapi.List{Services: []serviceapi.Service{
			{Name: "atelier", State: "running"},
			{Name: "rex", State: state, Error: "manager detail"},
		}})
		for _, format := range [][]string{nil, {"--json"}} {
			out, detail, code := cli(t, "", append([]string{"--endpoint", "unix://" + ts.Socket, "service", "list"}, format...)...)
			if (code != 0) != (state == "unknown") || !strings.Contains(out, "running") || !strings.Contains(out, state) || !strings.Contains(out, "manager detail") {
				t.Errorf("%s: %d %s %s", state, code, out, detail)
			}
			if len(format) > 0 && (hostRow(t, out)["error"] != nil) != (state == "unknown") {
				t.Errorf("wrong coverage %s", out)
			}
		}
	}
}
