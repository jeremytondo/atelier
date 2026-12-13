package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/command"
	"github.com/jeremytondo/atelier/internal/integrations/bootc"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/osapi"
	"github.com/jeremytondo/atelier/internal/testutil"
)

const switchDev = "sudo -n bootc switch --download-only ghcr.io/jeremytondo/atelier-os:dev"

// Compare the compiled CLI on two servers, independent RPC and direct
// recovery on a third fake. Only the chosen machine can run a command.
func TestCompiledOS(t *testing.T) {
	localFake, remoteFake := updatableOS(), updatableOS()
	local := startServer(t)
	remote := tailnetServer(t, 1, "me@example.com")
	there := "http://" + remote.Tailnet
	run := compiledCLI(t, local.Socket)
	t.Setenv("HOME", t.TempDir())
	notAtelierOS(t)
	osapi.Register(local.Server, osapi.Config{RebootWindow: time.Millisecond, BootID: func() string { return "before" }, Available: func() bool { return true }, Runner: localFake.runner})
	osapi.Register(remote.Server, osapi.Config{RebootWindow: time.Millisecond, BootID: func() string { return "before" }, Available: func() bool { return true }, Runner: remoteFake.runner})
	for _, tc := range []struct {
		args, params string
		changes      []string
	}{
		{"status", "{}", nil},
		{"update", "{}", []string{downloadOnly, applyStaged}},
		{"switch channel=dev reboot=false", `{"channel":"dev","reboot":false}`, []string{switchDev, applyStaged}},
		{"rollback reboot=false", `{"reboot":false}`, []string{"sudo -n bootc rollback"}},
		{"reboot", "{}", []string{rebootNow}},
		{"update reboot=true", `{"reboot":true}`, []string{downloadOnly, applyStaged + " --apply"}},
		{"switch channel=dev reboot=true", `{"channel":"dev","reboot":true}`, []string{switchDev, applyStaged + " --apply"}},
		{"rollback reboot=true", `{"reboot":true}`, []string{"sudo -n bootc rollback --apply"}},
	} {
		t.Run(tc.args, func(t *testing.T) {
			args := append([]string{"os", "--json"}, strings.Fields(tc.args)...)
			method := "os." + strings.Fields(tc.args)[0]
			state, exit := job.Succeeded, 0
			if method == "os.reboot" || strings.Contains(tc.args, "reboot=true") {
				state, exit = job.Unknown, 11
			}
			snapshot := func(raw json.RawMessage) json.RawMessage {
				t.Helper()
				if method == "os.status" {
					return raw
				}
				var w job.Waited
				if err := json.Unmarshal(raw, &w); err != nil || w.Kind != method || w.JobID == "" || !w.Done || w.State != state || w.Result == nil {
					t.Fatalf("unexpected job %s (%v)", raw, err)
				}
				return w.Result
			}
			fresh := func(f *fakeOS) {
				f.mu.Lock()
				defer f.mu.Unlock()
				fixture := updatableOS()
				f.status, f.steps, f.calls = fixture.status, fixture.steps, nil
				if method == "os.switch" {
					f.steps[applyStaged] = osStep{then: bootcJSON("dev", "v0.9.2", "v0.9.3-dev.1", false, "v0.9.1")}
				}
				f.steps[applyStaged+" --apply"] = osStep{}
				f.steps["sudo -n bootc rollback --apply"] = osStep{}
			}
			check := func(f *fakeOS) {
				t.Helper()
				if got := f.changes(); !slices.Equal(got, tc.changes) {
					t.Fatalf("ran %q, want %q", got, tc.changes)
				}
				if method == "os.status" && !slices.Equal(f.Calls(), []string{"sudo -n bootc status --json"}) {
					t.Fatalf("status calls %q", f.Calls())
				}
			}
			post := func(method, params string) json.RawMessage {
				t.Helper()
				resp := peerPOST(t, there, method, params)
				if !resp.valid() || resp.Error != nil {
					t.Fatalf("%s: %+v", method, resp)
				}
				return resp.Result
			}
			fresh(remoteFake)
			rpcResult := post(method, tc.params)
			if method != "os.status" {
				var started job.Snapshot
				if err := json.Unmarshal(rpcResult, &started); err != nil || started.JobID == "" {
					t.Fatalf("start %s: %v", rpcResult, err)
				}
				rpcResult = post("job.wait", fmt.Sprintf(`{"job_id":%q,"timeout":"5s"}`, started.JobID))
			}
			want := snapshot(rpcResult)
			check(remoteFake)
			direct := updatableOS()
			localOS(t, direct)
			for _, route := range []string{"local", "peer", "direct"} {
				fresh(localFake)
				fresh(remoteFake)
				fresh(direct)
				selected := localFake
				var out, stderr string
				var code int
				switch route {
				case "local":
					out, stderr, code = run(t, args...)
				case "peer":
					selected = remoteFake
					out, stderr, code = run(t, append([]string{"-S", there}, args...)...)
				case "direct":
					selected = direct
					t.Setenv(client.ServerEnv, there)
					t.Setenv("ATELIER_SOCKET", local.Socket)
					out, stderr, code = cli(t, "y\n", append(append([]string{"-S", "local"}, args...), "--direct")...)
				}
				wantExit := exit
				if route == "direct" {
					wantExit = 0
				}
				if code != wantExit || stderr != "" {
					t.Fatalf("%s: exit %d, stdout %s, stderr %s", route, code, out, stderr)
				}
				var got json.RawMessage
				oneLine(t, out, &got)
				if route != "direct" {
					got = snapshot(got)
				}
				testutil.SameJSON(t, route, got, string(want))
				check(selected)
				for _, f := range []*fakeOS{localFake, remoteFake, direct} {
					if f != selected && len(f.Calls()) != 0 {
						t.Fatalf("%s also ran %q on another machine", route, f.Calls())
					}
				}
			}
		})
	}
}

func TestOSDirectSelection(t *testing.T) {
	server, direct := updatableOS(), updatableOS()
	ts, host := osServer(t, true, server)
	t.Setenv("ATELIER_SOCKET", ts.Socket)
	localOS(t, direct)
	atelierLinux = func() (string, bool) { t.Fatal("probed local system for a non-local target"); return "", false }
	for _, action := range []string{"status", "update", "switch channel=dev", "rollback", "reboot"} {
		for _, target := range []string{host, "ws1", "https://ws1.example.com"} {
			for _, viaEnv := range []bool{true, false} {
				args := append([]string{"os"}, strings.Fields(action)...)
				args = append(args, "--direct", "--json")
				if viaEnv {
					t.Setenv(client.ServerEnv, target)
				} else {
					t.Setenv(client.ServerEnv, "local")
					args = append(args, "-S", target)
				}
				out, stderr, code := cli(t, "", args...)
				var e jsonError
				oneLine(t, stderr, &e)
				if code != 2 || out != "" || e.Error.Data.Code != "bad_request" || !strings.Contains(e.Error.Message, "--direct") || !strings.Contains(e.Error.Message, target) {
					t.Errorf("%v: exit %d, %q %q", args, code, out, stderr)
				}
			}
		}
	}
	if len(server.Calls()) != 0 || len(direct.Calls()) != 0 {
		t.Fatalf("server %q, direct %q", server.Calls(), direct.Calls())
	}
}

// Exercise the actual subprocess streams without contacting real sudo.
func TestOSDirectStatusStreams(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("HOME", dir)
	t.Setenv("ATELIER_SOCKET", filepath.Join(testutil.SocketDir(t), "missing.sock"))
	t.Setenv("STATUS", bootcJSON("stable", "v0.9.2", "", false, "v0.9.1"))
	const script = `#!/bin/sh
case "$*" in
  "bootc status --json")
    printf 'fixture prompt' >&2
    read -r answer && [ "$answer" = continue ] || exit 1 ;;
  "-n bootc status --json")
    if read -r answer; then exit 2; fi ;;
  *) exit 3 ;;
esac
printf '%s' "$STATUS"
`
	if err := os.WriteFile(filepath.Join(dir, "sudo"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	savedBootc := localBootc
	t.Cleanup(func() { localBootc = savedBootc })
	localBootc = func(streams command.Streams) bootc.Bootc { return bootc.Bootc{Streams: streams} }
	savedLinux, savedTTY := atelierLinux, osTerminal
	t.Cleanup(func() { atelierLinux, osTerminal = savedLinux, savedTTY })
	atelierLinux = func() (string, bool) { return "v0.9.2", true }
	osTerminal = func(any) bool { return true }
	out, stderr, code := cli(t, "continue\n", "os", "status", "--direct")
	if code != 0 || stderr != "fixture prompt" || !strings.Contains(out, "v0.9.2") {
		t.Fatalf("interactive: %d %q %q", code, out, stderr)
	}
	out, stderr, code = cli(t, "unread\n", "os", "status", "--direct", "--json")
	if code != 0 || stderr != "" || !strings.Contains(out, `"booted":"v0.9.2"`) {
		t.Fatalf("noninteractive: %d %q %q", code, out, stderr)
	}
}

func TestOSDirectPrivileges(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ATELIER_SOCKET", filepath.Join(testutil.SocketDir(t), "missing.sock"))
	saved := osTerminal
	t.Cleanup(func() { osTerminal = saved })
	for _, tc := range []struct {
		args        string
		tty, prompt bool
		apply       string
	}{
		{"update", true, true, applyStaged},
		{"update reboot=false", true, true, applyStaged},
		{"update reboot=true", true, true, applyStaged + " --apply"},
		{"update", false, false, applyStaged},
		{"update reboot=false --json", true, false, applyStaged},
		{"update reboot=true --json", false, false, applyStaged + " --apply"},
	} {
		t.Run(tc.args, func(t *testing.T) {
			fake := updatableOS()
			fake.steps[applyStaged+" --apply"] = osStep{}
			localOS(t, fake)
			osTerminal = func(any) bool { return tc.tty }
			out, stderr, code := cli(t, "yes\n", append([]string{"os", "--direct"}, strings.Fields(tc.args)...)...)
			if code != 0 || stderr != "" || strings.Contains(out, "[y/N]") {
				t.Fatalf("exit %d, %q %q", code, out, stderr)
			}
			want := []string{downloadOnly, tc.apply}
			if tc.prompt {
				for i := range want {
					want[i] = strings.Replace(want[i], "sudo -n ", "sudo ", 1)
				}
			}
			if got := fake.changes(); !slices.Equal(got, want) {
				t.Errorf("ran %q, want %q", got, want)
			}
			for _, call := range fake.Calls() {
				if strings.HasPrefix(call, "sudo -n ") == tc.prompt {
					t.Errorf("wrong sudo mode: %s", call)
				}
			}
		})
	}
	fake := updatableOS()
	localOS(t, fake)
	fake.statusErr = errors.New("sudo: a password is required")
	out, stderr, code := cli(t, "", "os", "rollback", "--direct", "--json")
	var e jsonError
	oneLine(t, stderr, &e)
	if code != 5 || out != "" || e.Error.Data.Code != "refused" || !strings.Contains(e.Error.Message, "sudo") || len(fake.changes()) != 0 {
		t.Errorf("denial: %d %q %q %q", code, out, stderr, fake.Calls())
	}
	fake.statusErr = nil
	fake.steps[rebootNow] = osStep{err: errors.New("sudo: 3 incorrect password attempts")}
	osTerminal = func(any) bool { return true }
	out, stderr, code = cli(t, "", "os", "reboot", "--direct")
	if code != 5 || out != "" || !strings.Contains(stderr, "refused") || !slices.Equal(fake.changes(), []string{"sudo systemctl reboot"}) {
		t.Errorf("denied reboot: %d %q %q %q", code, out, stderr, fake.Calls())
	}
	notAtelierOS(t)
	out, stderr, code = cli(t, "", "os", "status", "--direct")
	if code != 4 || out != "" || !strings.Contains(stderr, "Atelier OS") {
		t.Errorf("unsupported: %d %q %q", code, out, stderr)
	}
}

func TestOSLocalRecoveryHints(t *testing.T) {
	here, direct := updatableOS(), updatableOS()
	ts, host := osServer(t, true, here)
	t.Setenv("ATELIER_SOCKET", ts.Socket)
	t.Setenv(client.ServerEnv, host)
	localOS(t, direct)
	here.statusErr = errors.New("sudo: a password is required")
	out, stderr, code := cli(t, "", "-S", "local", "os", "update", "--json")
	var e jsonError
	oneLine(t, stderr, &e)
	if code != 5 || out != "" || !strings.Contains(e.Error.Message, "atelier -S local os status --direct") {
		t.Errorf("denied: %d %q %q", code, out, stderr)
	}
	here.statusErr = nil
	here.steps[rebootNow] = osStep{err: errors.New("sudo: a password is required")}
	out, stderr, code = cli(t, "", "-S", "local", "os", "reboot", "--json")
	var w job.Waited
	oneLine(t, out, &w)
	if code != 8 || stderr != "" || w.Error == nil || w.Error.Code != "refused" || !strings.Contains(w.Error.Message, "--direct") {
		t.Errorf("job: %d %q %q", code, out, stderr)
	}
	ts.Stop(t)
	t.Setenv(client.ServerEnv, "")
	out, stderr, code = cli(t, "", "os", "update")
	if code != 7 || out != "" || !strings.Contains(stderr, "atelier -S local os status --direct") {
		t.Errorf("offline: %d %q %q", code, out, stderr)
	}
	if len(direct.Calls()) != 0 || !slices.Equal(here.changes(), []string{rebootNow}) {
		t.Fatalf("server %q, direct %q", here.Calls(), direct.Calls())
	}
	direct.status = bootcJSON("stable", "v0.9.2", "v0.9.3", true, "v0.9.1")
	out, stderr, code = cli(t, "", "os", "status", "--direct")
	if code != 0 || stderr != "" || out != updatableTable || !slices.Equal(direct.Calls(), []string{"sudo -n bootc status --json"}) {
		t.Fatalf("offline recovery: %d %q %q %q", code, out, stderr, direct.Calls())
	}
}

func TestOSOfflineUsage(t *testing.T) {
	var requests atomic.Int32
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "unexpected request", 500)
	}))
	defer trap.Close()
	t.Setenv(client.ServerEnv, trap.URL)
	fake := updatableOS()
	localOS(t, fake)
	for _, bad := range []string{
		"os", "os channel", "os channel dev", "os update --reboot", "os rollback --reboot",
		"os switch dev", "os switch", "os switch channel=stabel", "os switch channel=dev channel=stable",
		"os update reboot=yes", "os update reboot=false reboot=true", "os status reboot=true", "os reboot reboot=false",
		"-S local os switch channel=bad --direct", "-S local os rollback --direct --reboot",
	} {
		out, stderr, code := cli(t, "", append(strings.Fields(bad), "--json")...)
		var e jsonError
		oneLine(t, stderr, &e)
		if code != 2 || out != "" || e.Error.Data.Code != "bad_request" {
			t.Errorf("%s: %d %q %q", bad, code, out, stderr)
		}
	}
	out, stderr, code := cli(t, "", "os", "switch", "--help")
	for _, piece := range []string{"os.switch", "channel=STRING", "reboot=true|false", "--direct", "stable", "dev"} {
		if code != 0 || stderr != "" || !strings.Contains(out, piece) {
			t.Errorf("help lacks %s: %d %q %q", piece, code, out, stderr)
		}
	}
	out, _, code = cli(t, "", "__complete", "os", "switch", "channel=dev", "reboot=")
	if code != 0 || !strings.Contains(out, "reboot=true") || !strings.Contains(out, "reboot=false") {
		t.Errorf("completion: %d %q", code, out)
	}
	if requests.Load() != 0 || len(fake.Calls()) != 0 {
		t.Fatalf("requests %d, calls %q", requests.Load(), fake.Calls())
	}
}

func TestOSLostMutationReply(t *testing.T) {
	fake := updatableOS()
	ts, host := osServer(t, true, fake)
	t.Setenv("ATELIER_SOCKET", ts.Socket)
	direct := updatableOS()
	localOS(t, direct)
	status := peerPOST(t, host, "server.status", "{}").Result
	doc := peerPOST(t, host, "help.method", `{"method":"os.update"}`).Result
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method     string
			ID, Params json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if req.Method == "os.update" {
			calls.Add(1)
			if string(req.Params) != `{"reboot":false}` {
				t.Errorf("params %s", req.Params)
			}
			panic(http.ErrAbortHandler)
		}
		var result json.RawMessage
		switch req.Method {
		case "server.status":
			result = status
		case "help.method":
			result = doc
		default:
			t.Errorf("unexpected method %s", req.Method)
			return
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, result)
	}))
	defer srv.Close()
	t.Setenv(client.ServerEnv, srv.URL)
	out, stderr, code := cli(t, "", "os", "update", "reboot=false", "--json")
	var e jsonError
	oneLine(t, stderr, &e)
	if code != 7 || out != "" || !strings.Contains(e.Error.Message, "may have") || strings.Contains(e.Error.Message, "--direct") || calls.Load() != 1 || len(fake.Calls()) != 0 || len(direct.Calls()) != 0 {
		t.Fatalf("exit %d %q %q, dispatches %d, local server %q, direct %q", code, out, stderr, calls.Load(), fake.Calls(), direct.Calls())
	}
}

func TestOSLostAfterRebootLog(t *testing.T) {
	original := reconnectLimit
	t.Cleanup(func() { reconnectLimit = original })
	reconnectLimit = 300 * time.Millisecond
	for _, asJSON := range []bool{true, false} {
		fake := updatableOS()
		release := make(chan struct{})
		fake.steps[applyStaged+" --apply"] = osStep{release: release}
		ts, host := osServer(t, true, fake)
		t.Cleanup(func() { close(release) })
		args := []string{"-S", host, "os", "update", "reboot=true"}
		if asJSON {
			args = append(args, "--json")
		}
		var out, stderr lockedBuffer
		done := make(chan error, 1)
		go func() { done <- run(context.Background(), args, strings.NewReader(""), &out, &stderr) }()
		testutil.WaitFor(t, 5*time.Second, func() bool {
			return slices.Contains(fake.changes(), applyStaged+" --apply") && (asJSON || strings.Contains(out.String(), "Requesting reboot into"))
		})
		ts.Stop(t)
		select {
		case err := <-done:
			if err != (exitError{7}) || !strings.Contains(stderr.String(), "outcome is unknown") || !strings.Contains(stderr.String(), "atelier -S "+host+" os status") || (asJSON && out.String() != "") || !slices.Equal(fake.changes(), []string{downloadOnly, applyStaged + " --apply"}) {
				t.Errorf("json=%t: %v %q %q, ran %q", asJSON, err, out.String(), stderr.String(), fake.Calls())
			}
		case <-time.After(5 * time.Second):
			t.Fatal("wait hung on disconnect")
		}
	}
}
