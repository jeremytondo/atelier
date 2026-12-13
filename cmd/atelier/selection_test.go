package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil"
)

// TestServerSelection drives the binary with two working destinations. Count
// calls on both sides so a successful result can't hide a second request.
func TestServerSelection(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "atelier")
	if out, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("building atelier: %v: %s", err, out)
	}
	fixture := func(host string, calls *atomic.Int32) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			var req rpc.Request
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Method != "server.whoami" {
				t.Errorf("%s: unexpected request %q: %v", host, req.Method, err)
				http.Error(w, "unexpected request", http.StatusBadRequest)
				return
			}
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"host":%q}}`, req.ID, host)
		}
	}
	var local, peer atomic.Int32
	socket := filepath.Join(testutil.SocketDir(t), "server.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	here := &http.Server{Handler: fixture("here", &local)}
	go here.Serve(listener)
	defer here.Close()
	mini := httptest.NewServer(fixture("mini", &peer))
	defer mini.Close()
	remote := mini.URL
	closed := httptest.NewServer(fixture("unreachable", &peer))
	closed.Close()
	down := "unix://" + filepath.Join(t.TempDir(), "gone.sock")

	for _, tc := range []struct {
		name, env, stale string
		args             []string
		exit             int
		want             string
		here, mini       int32
	}{
		{"default", "", "", []string{"whoami"}, 0, "here", 1, 0},
		{"before", "", "", []string{"-S", remote, "whoami"}, 0, "mini", 0, 1},
		{"after", "", "", []string{"whoami", "--server", remote}, 0, "mini", 0, 1},
		{"address and port", "", "", []string{"whoami", "--server=" + mini.Listener.Addr().String()}, 0, "mini", 0, 1},
		{"environment", remote, "", []string{"whoami"}, 0, "mini", 0, 1},
		{"override local", remote, "", []string{"-S", "local", "whoami"}, 0, "here", 1, 0},
		{"override remote", "local", "", []string{"whoami", "-S", remote}, 0, "mini", 0, 1},
		{"obsolete short", "", "", []string{"-H", remote, "whoami"}, 2, "unknown", 0, 0},
		{"obsolete long", "", "", []string{"whoami", "--host", remote}, 2, "unknown", 0, 0},
		{"obsolete short JSON", "", "", []string{"-H", remote, "whoami", "--json"}, 2, "unknown shorthand flag", 0, 0},
		{"obsolete long JSON", "", "", []string{"whoami", "--host", remote, "--json"}, 2, "unknown flag", 0, 0},
		{"stale", "", remote, []string{"whoami", "--json"}, 2, "ATELIER_SERVER", 0, 0},
		{"blank environment", " ", "", []string{"whoami"}, 0, "here", 1, 0},
		{"stale with blank environment", " ", remote, []string{"whoami"}, 2, "ATELIER_HOST", 0, 0},
		{"empty selector", "", "", []string{"whoami", "--server="}, 2, "--server", 0, 0},
		{"empty with peer default", remote, "", []string{"-S", "", "whoami"}, 2, "-S local", 0, 0},
		{"whitespace with peer default", remote, "", []string{"whoami", "--server", " \t", "--json"}, 2, "--server cannot be blank", 0, 0},
		{"help with stale default", "", remote, []string{"help", "whoami"}, 0, "--server", 0, 0},
		{"completion with stale default", "", remote, []string{"completion", "bash"}, 0, "bash completion", 0, 0},
		{"shell completion", "", remote, []string{"__complete", "who"}, 0, "whoami", 0, 0},
		{"shell completion without descriptions", "", remote, []string{"__completeNoDesc", "who"}, 0, "whoami", 0, 0},
		{"override stale", "", remote, []string{"whoami", "-S", "local"}, 0, "here", 1, 0},
		{"new default wins", remote, "local", []string{"whoami"}, 0, "mini", 0, 1},
		{"down", "", "", []string{"-S", down, "whoami"}, 7, "unavailable", 0, 0},
		{"closed TCP peer", "", "", []string{"whoami", "--server", closed.URL}, 7, "unavailable", 0, 0},
		{"down by default", down, "", []string{"whoami"}, 7, "unavailable", 0, 0},
		{"local only", remote, "", []string{"skill", "show"}, 2, "-S local", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local.Store(0)
			peer.Store(0)
			cmd := exec.Command(binary, tc.args...)
			cmd.Env = []string{"ATELIER_SOCKET=" + socket, "ATELIER_SERVER=" + tc.env, "ATELIER_HOST=" + tc.stale}
			var stderr strings.Builder
			cmd.Stderr = &stderr
			stdout, err := cmd.Output()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.exit {
				t.Errorf("atelier %v: %v, want exit %d", tc.args, err, tc.exit)
			}
			out, other := string(stdout), stderr.String()
			if tc.exit != 0 {
				out, other = other, out
				if slices.Contains(tc.args, "--json") {
					var got jsonError
					oneLine(t, out, &got)
					if got.Error.Data.Code != "bad_request" {
						t.Errorf("want bad_request, got %q", out)
					}
					out = got.Error.Message
				}
			}
			if tc.args[0] == cobra.ShellCompRequestCmd || tc.args[0] == cobra.ShellCompNoDescRequestCmd {
				// Cobra may log its directive on stderr. Check the shell protocol on stdout.
				line, directive, _ := strings.Cut(out, "\n")
				candidate, _, described := strings.Cut(line, "\t")
				if candidate != tc.want || described != (tc.args[0] == cobra.ShellCompRequestCmd) ||
					directive != fmt.Sprintf(":%d\n", cobra.ShellCompDirectiveNoFileComp) {
					t.Errorf("atelier %v: stdout %q, want completion for %q", tc.args, stdout, tc.want)
				}
				if strings.Contains(other, "atelier:") || strings.Contains(other, "ATELIER_HOST") || strings.Contains(other, "ATELIER_SERVER") {
					t.Errorf("atelier %v: unexpected selector error on stderr: %q", tc.args, other)
				}
			} else if other != "" || !strings.Contains(out, tc.want) {
				t.Errorf("atelier %v: stdout %q, stderr %q, want %q", tc.args, stdout, stderr.String(), tc.want)
			}
			if local.Load() != tc.here || peer.Load() != tc.mini {
				t.Errorf("calls here/mini = %d/%d, want %d/%d", local.Load(), peer.Load(), tc.here, tc.mini)
			}
		})
	}
}
