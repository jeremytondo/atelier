package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/service"
	"github.com/jeremytondo/atelier/internal/serviceapi"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

func serveServices(t *testing.T, ts *testserver.Server, runner service.Runner) {
	t.Helper()
	home := t.TempDir()
	t3 := filepath.Join(home, ".local", "bin", "t3")
	if err := os.MkdirAll(filepath.Dir(t3), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(t3, []byte("#!/bin/sh\necho 'Status: installed · t3@0.1.15'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	absent := func(context.Context) (string, error) { return "", errors.New("offline") }
	serviceapi.Register(ts.Server, serviceapi.Config{
		Platform: service.Linux, Home: home, T3Home: filepath.Join(home, ".t3"), UID: new(1000), Runner: runner, SelfRestartDelay: time.Hour,
		Versions: serviceapi.VersionProbes{Rex: absent, T3: absent},
	})
}

func TestCompiledService(t *testing.T) {
	local, remote := startServer(t), tailnetServer(t, 1, "me@example.com")
	run := compiledCLI(t, local.Socket)
	t.Setenv("HOME", t.TempDir())
	here, there := &fakeSystemd{}, &fakeSystemd{}
	serveServices(t, local, here)
	serveServices(t, remote, there)
	count := func(r *fakeSystemd) int {
		r.mu.Lock()
		defer r.mu.Unlock()
		n := 0
		for _, call := range r.calls {
			if call == "systemctl --user restart rex.service" {
				n++
			}
		}
		return n
	}
	for _, tc := range []struct {
		target        string
		prefix        []string
		local, remote int
	}{
		{"unix://" + local.Socket, nil, 2, 0},
		{"http://" + remote.Tailnet, []string{"--endpoint", "http://" + remote.Tailnet}, 2, 2},
	} {
		post := func(method, params string) json.RawMessage {
			t.Helper()
			r := peerPOST(t, tc.target, method, params)
			if !r.valid() || r.Error != nil {
				t.Fatalf("%s: %+v", method, r.Error)
			}
			return r.Result
		}
		command := func(args ...string) json.RawMessage {
			t.Helper()
			out, stderr, code := run(t, append(append(tc.prefix, "service", "--json"), args...)...)
			if code != 0 || stderr != "" {
				t.Fatalf("%v: exit %d stdout %s stderr %s", args, code, out, stderr)
			}
			var raw json.RawMessage
			oneLine(t, out, &raw)
			return raw
		}
		row := hostRow(t, string(command("list")))
		delete(row, "host")
		b, _ := json.Marshal(row)
		testutil.SameJSON(t, "list", b, string(post("service.list", "{}")))
		for _, action := range []struct{ verb, name string }{{"restart", "rex"}, {"repair", "t3"}} {
			var start struct {
				ID string `json:"job_id"`
			}
			if err := json.Unmarshal(post("service."+action.verb, fmt.Sprintf(`{"name":%q}`, action.name)), &start); err != nil || start.ID == "" {
				t.Fatalf("start: %v %+v", err, start)
			}
			waited := post("job.wait", fmt.Sprintf(`{"job_id":%q,"timeout":"5s"}`, start.ID))
			result := func(raw json.RawMessage) json.RawMessage {
				t.Helper()
				var job struct {
					Done        bool
					State, Kind string
					Result      json.RawMessage
				}
				if err := json.Unmarshal(raw, &job); err != nil || !job.Done || job.State != "succeeded" || job.Kind != "service."+action.verb || job.Result == nil {
					t.Fatalf("job: %v %s", err, raw)
				}
				return job.Result
			}
			testutil.SameJSON(t, action.verb, result(command(action.verb, "name="+action.name)), string(result(waited)))
		}
		// The fake manager cannot restart T3. A failed job belongs on
		// stdout with job wait's exit code, not in a usage error.
		out, stderr, code := run(t, append(tc.prefix, "service", "restart", "name=t3", "--json")...)
		var failed struct {
			State string
			Done  bool
			Error *struct{ Message string }
		}
		oneLine(t, out, &failed)
		if code != 8 || stderr != "" || !failed.Done || failed.State != "failed" || failed.Error == nil {
			t.Fatalf("failed restart: exit %d stdout %q stderr %q", code, out, stderr)
		}
		if count(here) != tc.local || count(there) != tc.remote {
			t.Fatalf("restarts: here %d there %d", count(here), count(there))
		}
	}
}

func TestServicePreflight(t *testing.T) {
	var requests atomic.Int32
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "unexpected request", 500)
	}))
	defer trap.Close()
	run := compiledCLI(t, filepath.Join(testutil.SocketDir(t), "unused.sock"))
	fail := func(target string, exit int, code string, args ...string) string {
		t.Helper()
		out, stderr, got := run(t, append(append([]string{"--endpoint", target, "service"}, args...), "--json")...)
		var reply peerReply
		oneLine(t, stderr, &reply)
		if got != exit || out != "" || reply.Error == nil || reply.Error.Data.Code != code || reply.Error.Message == "" {
			t.Fatalf("%v: exit %d stdout %q stderr %q", args, got, out, stderr)
		}
		return reply.Error.Message
	}
	for _, args := range []string{
		"list name=rex", "restart", "restart rex", "restart name=rex name=rex", "restart name=rex force=true",
		"restart name=rex force=1", "restart name=atelier --force", "restart name=sshd", "restart Name=rex",
		"repair name=rex", "logs name=rex -n 5", "logs name=rex --lines=3", "logs name=t3 --follow",
		"logs name=t3 follow=true", "logs name=rex lines=-1", "logs name=rex lines=2001", "logs name=rex lines=2.0",
	} {
		fail(trap.URL, 2, "bad_request", strings.Fields(args)...)
	}
	if requests.Load() != 0 {
		t.Fatalf("%d requests on invalid input", requests.Load())
	}

	ts := tailnetServer(t, 1, "me@example.com")
	serveServices(t, ts, &fakeSystemd{})
	peer := "http://" + ts.Tailnet
	def := peerPOST(t, peer, "help.method", `{"method":"service.restart"}`).Result
	for _, tc := range []struct {
		name       string
		change     func(map[string]any)
		exit       int
		code, hint string
	}{
		{"capability", func(m map[string]any) { m["available"] = false; m["unavailable_reason"] = "capability_unavailable" }, 4, "not_supported", "systemd"},
		{"denied", func(m map[string]any) { m["available"] = false; m["unavailable_reason"] = "local_only" }, 5, "refused", "local"},
		{"type", func(m map[string]any) {
			m["params"].(map[string]any)["properties"].(map[string]any)["name"] = map[string]any{"type": "integer"}
		}, 4, "not_supported", "name"},
		{"required", func(m map[string]any) { m["params"].(map[string]any)["required"] = []string{"name", "force"} }, 4, "not_supported", "force"},
		{"result", func(m map[string]any) { delete(m, "result") }, 4, "not_supported", "result"},
		{"nullable result field", func(m map[string]any) {
			m["result"].(map[string]any)["properties"].(map[string]any)["job_id"].(map[string]any)["nullable"] = true
		}, 4, "not_supported", "result"},
		{"older", nil, 4, "not_supported", "revision"},
		{"wrong job", func(map[string]any) {}, 7, "unavailable", "different job"},
		{"lost reply", func(map[string]any) {}, 7, "unavailable", "may have"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var doc map[string]any
			if err := json.Unmarshal(def, &doc); err != nil {
				t.Fatal(err)
			}
			status := `{"api_revision":9,"api_min_revision":9,"host_id":"target"}`
			if tc.change == nil {
				status = `{"api_revision":7,"api_min_revision":7}`
			} else {
				tc.change(doc)
			}
			method, _ := json.Marshal(doc)
			var actions atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Method     string
					ID, Params json.RawMessage
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				switch req.Method {
				case "server.status":
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, status)
				case "help.method":
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, method)
				case "service.restart":
					actions.Add(1)
					if string(req.Params) != `{"force":false,"name":"rex"}` {
						t.Errorf("request params: %s", req.Params)
					}
					if tc.name == "lost reply" {
						panic(http.ErrAbortHandler)
					}
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"job_id":"job_test","host_id":"target","kind":"service.restart","state":"running"}}`, req.ID)
				case "job.wait":
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"job_id":"job_other","kind":"service.restart","state":"succeeded","done":true}}`, req.ID)
				default:
					t.Errorf("dispatched %s", req.Method)
				}
			}))
			defer server.Close()
			args := []string{"restart", "name=rex"}
			var want int32
			if tc.exit == 7 {
				want = 1
				args = append(args, "force=false")
			}
			msg := fail(server.URL, tc.exit, tc.code, args...)
			if got := actions.Load(); got != want {
				t.Errorf("dispatched %d actions, want %d", got, want)
			}
			if !strings.Contains(msg, tc.hint) {
				t.Errorf("expected %q in %q", tc.hint, msg)
			}
		})
	}
}

// Wait for the first line to reach the compiled CLI before writing a
// second one. The fake journal stays open until the CLI cancels the job.
type journal struct {
	fakeSystemd
	next, stopped chan struct{}
}

func (j *journal) Run(ctx context.Context, out, _ io.Writer, name string, args ...string) error {
	defer close(j.stopped)
	fmt.Fprintln(out, name, strings.Join(args, " "))
	select {
	case <-j.next:
		fmt.Fprintln(out, "second")
	case <-ctx.Done():
		return ctx.Err()
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestServiceFollow(t *testing.T) {
	ts := tailnetServer(t, 1, "me@example.com")
	build := buildCLI(t, filepath.Join(testutil.SocketDir(t), "missing.sock"))
	t.Setenv("HOME", t.TempDir())
	j := &journal{next: make(chan struct{}), stopped: make(chan struct{})}
	serveServices(t, ts, j)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := build(ctx, "service", "logs", "name=rex", "lines=20", "-f", "--json", "--endpoint", "http://"+ts.Tailnet)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cancel()
			cmd.Wait()
		}
	}()
	reader := bufio.NewReader(out)
	for i, want := range []string{"journalctl --user --unit rex.service --no-pager --lines 20 --follow", "second"} {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading log: %v", err)
		}
		var got struct {
			Number int `json:"line_no"`
			Line   string
		}
		oneLine(t, line, &got)
		if got.Number != i+1 || got.Line != want {
			t.Fatalf("line %d: %q", i, line)
		}
		if i == 0 {
			close(j.next)
		}
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil || stderr.Len() != 0 {
		t.Fatalf("interrupt: %v %s", err, stderr.String())
	}
	select {
	case <-j.stopped:
	case <-ctx.Done():
		t.Fatal("follow not canceled")
	}
}
