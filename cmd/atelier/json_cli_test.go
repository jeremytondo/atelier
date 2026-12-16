package main

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
)

// Give the binary an empty home and PATH, and only the test's socket.
func buildCLI(t *testing.T, socket string) func(context.Context, ...string) *exec.Cmd {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "atelier")
	if out, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("building atelier: %v\n%s", err, out)
	}
	home := t.TempDir()
	return func(ctx context.Context, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Dir = home
		cmd.Env = []string{"HOME=" + home, "PATH=" + home, "ATELIER_SOCKET=" + socket}
		return cmd
	}
}

func compiledCLI(t *testing.T, socket string, env ...string) func(*testing.T, ...string) (string, string, int) {
	t.Helper()
	command := buildCLI(t, socket)
	return func(t *testing.T, args ...string) (string, string, int) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := command(ctx, args...)
		cmd.Env = append(cmd.Env, env...)
		var stdout, stderr strings.Builder
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil && (cmd.ProcessState == nil || !cmd.ProcessState.Exited()) {
			t.Fatalf("atelier %q: %v", args, err)
		}
		return stdout.String(), stderr.String(), cmd.ProcessState.ExitCode()
	}
}

// Exercise main's exit status and both pipes, including errors before RunE.
func TestCompiledJSON(t *testing.T) {
	ts, _ := jobServer(t)
	runCLI := compiledCLI(t, ts.Socket)

	for _, tt := range []struct {
		args string
		json bool
	}{
		{"--json status --nope", true},
		{"status --nope --json", true},
		{"--json --nope", true},
		{"--nope --json", true},
		{"--nope status --json", true},
		{"--nope setup --role --json", false},
		{"--json --nope skill setup --agent --json=false", true},
		{"--json=false --nope skill setup --agent --json", false},
		{"--nope skill setup --agent -- --json", true},
		{"--nope skill setup --role --json", true},
		{"skill --agent --json setup --nope", false},
		{"skill --agent -- setup --nope --json", true},
		{"--nope --endpoint setup skill setup --agent --json", false},
		{"job --nope list --state --json", true},
		{"--=broken --json", true},
		{"--timeout invalid --json status", true},
		{"--json --timeout", true},
		{"--json --json=invalid", true},
		{"setup extra --json", true},
		{"setup --nope --json", true},
		{"completion bash --json", true},
		{"status --nope --json=false", false},
		{"--json status --nope --json=0", false},
		{"--json=false status --nope --json=1", true},
		{"status --nope -- --json", false},
		{"status -- --json", false},
		{"status --nope --endpoint --json", false},
		{"status --nope --endpoint --json", false},
		{"events --nope --topic --json", false},
		{"server logs -fn --json", false},
		{"server logs -ninvalid --json", true},
		{"setup --nope --role --json", false},
		{"--json status --nope --endpoint --json=false", true},
		{"status --nope --endpoint -- --json", true},
	} {
		t.Run(tt.args, func(t *testing.T) {
			args := strings.Fields(tt.args)
			// Verify rejection before any command work, especially setup.
			if ran, _, _, _ := runStubbed(t, args); ran {
				t.Fatal("command ran despite usage error")
			}
			stdout, stderr, code := runCLI(t, args...)
			if code != 2 || stdout != "" {
				t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
			}
			if tt.json {
				var got jsonError
				oneLine(t, stderr, &got)
				if got.Error.Data.Code != "bad_request" || got.Error.Message == "" {
					t.Errorf("want bad_request, got %q", stderr)
				}
			} else if !strings.HasPrefix(stderr, "atelier: bad_request: ") || strings.Count(stderr, "\n") != 1 || !strings.HasSuffix(stderr, "\n") {
				t.Errorf("want one plain-text error line, got %q", stderr)
			}
		})
	}

	for _, tt := range []struct {
		args  string
		exit  int
		code  rpc.ErrorCode
		field string
	}{
		{`api call help.method {"name":"x"} --json`, 2, rpc.CodeBadRequest, "name"},
		{"api call no.such --json", 3, rpc.CodeNotFound, ""},
	} {
		t.Run(tt.args, func(t *testing.T) {
			stdout, stderr, code := runCLI(t, strings.Fields(tt.args)...)
			var got struct{ Error *rpc.Error }
			oneLine(t, stderr, &got)
			if code != tt.exit || stdout != "" || got.Error == nil || got.Error.Data.Code != tt.code || got.Error.Data.Field != tt.field {
				t.Errorf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
			}
		})
	}

	t.Run("help", func(t *testing.T) {
		stdout, stderr, code := runCLI(t, "setup", "--help", "--json")
		if code != 0 || stderr != "" || !strings.Contains(stdout, "Usage:") {
			t.Errorf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
		}
	})
	t.Run("doctor", func(t *testing.T) {
		// The isolated PATH has no atelier, so doctor completes with a
		// failed check and exits 1. Its report still belongs on stdout.
		stdout, stderr, code := runCLI(t, "doctor", "--json")
		var report struct{ Checks []struct{ Name string } }
		oneLine(t, stdout, &report)
		if code != 1 || stderr != "" || len(report.Checks) == 0 {
			t.Errorf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
		}
	})
	t.Run("results", func(t *testing.T) {
		id := startJob(t, ts, stepsParams{Steps: 2})
		stdout, stderr, code := runCLI(t, "job", "wait", "job_id="+id, "--json")
		var result job.Waited
		oneLine(t, stdout, &result)
		if code != 0 || stderr != "" || !result.Done || result.JobID != id {
			t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
		}
		stdout, stderr, code = runCLI(t, "job", "logs", "job_id="+id, "--json")
		lines := strings.SplitAfter(stdout, "\n")
		if code != 0 || stderr != "" || len(lines) != 3 || lines[2] != "" {
			t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
		}
		for i, line := range lines[:2] {
			var log job.LogLine
			oneLine(t, line, &log)
			if log.LineNo != i+1 {
				t.Errorf("log line %d: %q", i+1, line)
			}
		}
	})
}
