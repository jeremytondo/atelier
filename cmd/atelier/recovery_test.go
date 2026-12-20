package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/osapi"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

// Exercise the public CLI and an independent JSON-RPC client on the same
// job, with a second local server as a trap for unintended fallback.
func TestRecoveryBoot(t *testing.T) {
	local := startServer(t)
	trap := updatableOS()
	osapi.Register(local.Server, osapi.Config{Available: func() bool { return true }, Runner: trap.runner})
	run := compiledCLI(t, local.Socket)
	t.Setenv("HOME", t.TempDir())
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"job", "--help"}, []string{"job wait ", "host_id", "verification", "job list"}},
		{[]string{"skill", "show"}, []string{"job wait", "host_id", "job list"}},
	} {
		out, stderr, code := run(t, tc.args...)
		for _, key := range tc.want {
			if code != 0 || !strings.Contains(out, key) {
				t.Fatalf("%v missing %q, exit %d %s", tc.args, key, code, stderr)
			}
		}
	}
	image := "sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, digest, state string
		exit                int
	}{
		{"verified", image, "succeeded", 0},
		{"wrong deployment", "sha256:" + strings.Repeat("b", 64), "failed", 8},
		{"missing evidence", "", "unknown", 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := updatableOS()
			fake.steps[downloadOnly] = osStep{then: strings.ReplaceAll(bootcJSON("stable", "v1", "v2", true, ""), "sha256:0123", image)}
			launch := func(dir, boot string, f *fakeOS) *testserver.Server {
				return testserver.StartWith(t, testserver.Options{Dir: dir, Configure: func(s *server.Server) {
					osapi.Register(s, osapi.Config{Available: func() bool { return true }, Runner: f.runner, BootID: func() string { return boot }})
				}})
			}
			first := launch("", "old", fake)
			host := "unix://" + first.Socket
			out, stderr, code := run(t, "--endpoint", host, "os", "update", "--reboot=true", "--no-wait", "--json")
			var accepted struct {
				ID    string `json:"job_id"`
				Host  string `json:"host_id"`
				State string
			}
			oneLine(t, out, &accepted)
			if code != 0 || stderr != "" || accepted.ID == "" || accepted.Host == "" || accepted.State != "running" {
				t.Fatalf("acceptance %d %s %s", code, out, stderr)
			}
			testutil.WaitFor(t, 5*time.Second, func() bool { return slices.Contains(fake.changes(), applyStaged+" --apply") })
			first.Stop(t)
			after := updatableOS()
			after.status = strings.ReplaceAll(bootcJSON("stable", "v2", "", false, "v1"), "sha256:0123", tc.digest)
			next := launch(first.Dir, "new", after)
			id := accepted.ID
			out, stderr, code = run(t, "--endpoint", host, "job", "wait", id, "--json")
			if code != tc.exit || stderr != "" {
				t.Fatalf("wait %d %s %s", code, out, stderr)
			}
			var got struct {
				ID           string `json:"job_id"`
				Host         string `json:"host_id"`
				State        string
				Done         bool
				Verification struct {
					Expected string `json:"expected_digest"`
					Observed string `json:"observed_digest"`
				}
			}
			oneLine(t, out, &got)
			if !got.Done || got.State != tc.state || got.ID != accepted.ID || got.Host != accepted.Host || got.Verification.Expected != image || got.Verification.Observed != tc.digest {
				t.Fatal(out)
			}
			reply := peerPOST(t, host, "job.wait", fmt.Sprintf(`{"job_id":%q,"timeout":"0s"}`, accepted.ID))
			testutil.SameJSON(t, "independent client", reply.Result, out)
			text, _, code := run(t, "--endpoint", host, "job", "get", id)
			if code != 0 || !strings.Contains(text, tc.state) || !strings.Contains(text, image) {
				t.Fatal(text)
			}
			if _, _, code := run(t, "--endpoint", "unix://"+local.Socket, "job", "get", id, "--json"); code != 3 {
				t.Fatalf("different host returned %d", code)
			}
			if !slices.Equal(fake.changes(), []string{downloadOnly, applyStaged + " --apply"}) || len(after.changes())+len(trap.Calls()) != 0 {
				t.Fatal("unexpected replay or fallback")
			}
			// Age the private fixture to exercise expiry on the next startup.
			next.Stop(t)
			path := filepath.Join(first.Dir, "jobs.json")
			data, err := os.ReadFile(path)
			var history []map[string]any
			if err != nil || json.Unmarshal(data, &history) != nil || len(history) != 1 {
				t.Fatalf("history %s %v", data, err)
			}
			history[0]["started_at"] = time.Now().Add(-26 * time.Hour)
			history[0]["ended_at"] = time.Now().Add(-25 * time.Hour)
			data, _ = json.Marshal(history)
			if err = os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			launch(first.Dir, "new", after)
			if _, _, code := run(t, "--endpoint", host, "job", "get", id); code != 3 {
				t.Fatalf("expired job returned %d", code)
			}
			missing := peerPOST(t, host, "job.get", fmt.Sprintf(`{"job_id":%q}`, accepted.ID))
			if missing.Error == nil || missing.Error.Data.Code != "not_found" {
				t.Fatalf("expired RPC %+v", missing)
			}
			t.Logf("one update, one apply, no replay. CLI and RPC %s. Other target and expired record not_found", tc.state)
		})
	}
}

func TestRecoveryFirstReply(t *testing.T) {
	ts := startServer(t)
	run := compiledCLI(t, ts.Socket)
	t.Setenv("HOME", t.TempDir())
	runner := &fakeSystemd{}
	serveServices(t, ts, runner)
	host := "unix://" + ts.Socket
	for range 2 {
		if out, err, code := run(t, "--endpoint", host, "service", "restart", "rex"); code != 0 {
			t.Fatal(out, err)
		}
	}
	count := func() int {
		runner.mu.Lock()
		defer runner.mu.Unlock()
		n := 0
		for _, c := range runner.calls {
			if c == "systemctl --user restart rex.service" {
				n++
			}
		}
		return n
	}
	for _, after := range []bool{false, true} {
		for _, asJSON := range []bool{false, true} {
			var attempts atomic.Int32
			proxy := recoveryProxy(t, ts, func(w http.ResponseWriter, r *http.Request, method string, next http.Handler) {
				if method != "service.restart" {
					next.ServeHTTP(w, r)
					return
				}
				attempts.Add(1)
				if after {
					next.ServeHTTP(httptest.NewRecorder(), r)
				}
				panic(http.ErrAbortHandler)
			})
			before := count()
			args := []string{"--endpoint", proxy.host, "service", "restart", "rex"}
			if asJSON {
				args = append(args, "--json")
			}
			out, stderr, code := run(t, args...)
			if code != 7 || out != "" || !strings.Contains(stderr, "acceptance unknown") || !strings.Contains(stderr, "job list") || !strings.Contains(stderr, "service list") || !strings.Contains(stderr, proxy.host) || attempts.Load() != 1 {
				t.Fatalf("lost reply %d %s %s", code, out, stderr)
			}
			if asJSON && (!strings.Contains(stderr, `"acceptance":"unknown"`) || strings.Contains(stderr, `"job_id":`)) {
				t.Fatal(stderr)
			}
			want := before
			if after {
				want++
			}
			testutil.WaitFor(t, 3*time.Second, func() bool { return len(ts.Jobs().List(job.Running)) == 0 })
			list, _, code := run(t, "--endpoint", proxy.host, "job", "list", "--json")
			if code != 0 || strings.Count(list, `"kind":"service.restart"`) != want || count() != want {
				t.Fatalf("changes %d expected %d list %s", count(), want, list)
			}
			if _, _, code := run(t, "--endpoint", proxy.host, "service", "list"); code != 0 {
				t.Fatal("state unavailable")
			}
			t.Logf("after acceptance %t JSON %t. One request, %d new effects, %d similar records", after, asJSON, want-before, want)
		}
	}
	// Escaping a control in a copyable selector would point to a different socket.
	proxy := recoveryProxy(t, ts, func(w http.ResponseWriter, r *http.Request, method string, next http.Handler) {
		if method == "service.restart" {
			panic(http.ErrAbortHandler)
		}
		next.ServeHTTP(w, r)
	})
	path := filepath.Join(testutil.SocketDir(t), "test\t.sock")
	if err := os.Symlink(strings.TrimPrefix(proxy.host, "unix://"), path); err != nil {
		t.Fatal(err)
	}
	_, detail, code := run(t, "--endpoint", "unix://"+path, "service", "restart", "rex")
	if code != 7 || !strings.Contains(detail, "acceptance unknown") || strings.Contains(detail, "atelier -S") || strings.Contains(detail, "\t") {
		t.Fatalf("unsafe recovery hint: %d %q", code, detail)
	}
}

func TestMacStartLostReply(t *testing.T) {
	ts := startServer(t)
	run := compiledCLI(t, ts.Socket)
	t.Setenv("HOME", t.TempDir())
	var attempts atomic.Int32
	proxy := recoveryProxy(t, ts, func(w http.ResponseWriter, r *http.Request, method string, next http.Handler) {
		if method == "mac_test.start" {
			attempts.Add(1)
			panic(http.ErrAbortHandler)
		}
		next.ServeHTTP(w, r)
	})
	_, detail, code := run(t, "--endpoint", proxy.host, "api", "call", "mac_test.start", "{}")
	if code != 7 || attempts.Load() != 1 || strings.Count(detail, "job list") != 1 || !strings.Contains(detail, proxy.host) {
		t.Fatalf("lost start reply: %d %s", code, detail)
	}
}

func TestRecoveryInterrupt(t *testing.T) {
	ts := startServer(t)
	build := buildCLI(t, ts.Socket)
	t.Setenv("HOME", t.TempDir())
	fake := updatableOS()
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	step := fake.steps[downloadOnly]
	step.release = release
	fake.steps[downloadOnly] = step
	osapi.Register(ts.Server, osapi.Config{Available: func() bool { return true }, Runner: fake.runner})
	waiting := make(chan struct{})
	var once sync.Once
	proxy := recoveryProxy(t, ts, func(w http.ResponseWriter, r *http.Request, method string, next http.Handler) {
		if method == "job.wait" {
			once.Do(func() { close(waiting) })
		}
		next.ServeHTTP(w, r)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	events, err := testclient.New(t, ts).Subscribe(ctx, []string{job.Topic})
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	cmd := build(ctx, "--endpoint", proxy.host, "os", "update", "--json")
	var out, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cancel()
			cmd.Wait()
		}
	}()
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil || cmd.ProcessState.ExitCode() != 7 || out.Len() != 0 {
		t.Fatalf("interrupt %v %s %s", err, out.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "interrupted wait") || strings.Contains(stderr.String(), "lost job") {
		t.Fatalf("local interruption: %s", stderr.String())
	}
	list := ts.Jobs().List(job.Running)
	if len(list) != 1 || list[0].CancelRequested || !strings.Contains(stderr.String(), list[0].JobID) || !strings.Contains(stderr.String(), proxy.host) {
		t.Fatalf("wait changed job or failed to retain identity: %v %s", list, stderr.String())
	}
	finish()
	id := list[0].JobID
	wait := build(ctx, "--endpoint", proxy.host, "job", "wait", id, "--json")
	output, err := wait.Output()
	if err != nil || !slices.Equal(fake.changes(), []string{downloadOnly, applyStaged}) {
		t.Fatalf("fresh wait %v %s changes %v", err, output, fake.changes())
	}
	reply := peerPOST(t, proxy.host, "job.wait", fmt.Sprintf(`{"job_id":%q}`, id))
	testutil.SameJSON(t, "fresh wait", reply.Result, string(output))
	var completed job.Waited
	oneLine(t, string(output), &completed)
	for {
		ev, err := events.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var data job.Event
		if json.Unmarshal(ev.Data, &data) != nil || data.JobID != id || data.JobKind != completed.Kind {
			t.Fatalf("unexpected event %s", ev.Data)
		}
		if data.Kind == job.EventDone {
			if data.State != completed.State {
				t.Fatalf("state mismatch %s", ev.Data)
			}
			testutil.SameJSON(t, "event result", data.Result, string(completed.Result))
			break
		}
	}
}

func TestRecoveryLogGap(t *testing.T) {
	ts := startServer(t)
	run := compiledCLI(t, ts.Socket)
	t.Setenv("HOME", t.TempDir())
	burst := make(chan struct{})
	done := make(chan struct{})
	start, err := ts.Jobs().Start("test.stream", func(ctx context.Context, o *job.Job) (any, error) {
		defer close(done)
		o.Logf("first")
		select {
		case <-burst:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		for i := range 150 {
			o.Logf("%03d%s", i, strings.Repeat("x", 4000))
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	testutil.WaitFor(t, time.Second, func() bool { s, _ := ts.Jobs().Get(start.JobID, false); return s.LogLines == 1 })
	var sessions, reads atomic.Int32
	proxy := recoveryProxy(t, ts, func(w http.ResponseWriter, r *http.Request, method string, next http.Handler) {
		if r.URL.Path == "/ws" && sessions.Add(1) == 1 {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.CloseNow()
			var sub struct{ ID json.RawMessage }
			if wsjson.Read(r.Context(), conn, &sub) != nil {
				return
			}
			if err := wsjson.Write(r.Context(), conn, map[string]any{"jsonrpc": "2.0", "id": sub.ID, "result": map[string]string{"subscription_id": "fixture"}}); err != nil {
				t.Error(err)
				return
			}
			select {
			case <-done:
				conn.Close(websocket.StatusPolicyViolation, rpc.SlowConsumerReason)
			case <-r.Context().Done():
			}
			return
		}
		next.ServeHTTP(w, r)
		if method == "job.get" && reads.Add(1) == 1 {
			close(burst)
		}
	})
	out, stderr, code := run(t, "--endpoint", proxy.host, "job", "logs", start.JobID, "-f", "--json")
	if code != 0 || sessions.Load() != 2 || strings.Count(out, `"line":"first"`) != 1 || !strings.Contains(out, `"line_no":151,`) || !strings.Contains(stderr, `"gap_from":2`) {
		t.Fatalf("exit %d, %d subscriptions, %d bytes, %s", code, sessions.Load(), len(out), stderr)
	}
}

func TestRecoveryChangedHost(t *testing.T) {
	ts := startServer(t)
	run := compiledCLI(t, ts.Socket)
	t.Setenv("HOME", t.TempDir())
	serveServices(t, ts, &fakeSystemd{})
	var waits, mutations atomic.Int32
	proxy := recoveryProxy(t, ts, func(w http.ResponseWriter, r *http.Request, method string, next http.Handler) {
		switch method {
		case "service.restart":
			mutations.Add(1)
		case "job.wait":
			waits.Add(1)
			panic(http.ErrAbortHandler)
		case "server.status":
			if waits.Load() > 0 {
				rec := httptest.NewRecorder()
				next.ServeHTTP(rec, r)
				var reply map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
					t.Error(err)
					return
				}
				reply["result"].(map[string]any)["host_id"] = "different"
				json.NewEncoder(w).Encode(reply)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
	out, stderr, code := run(t, "--endpoint", proxy.host, "service", "restart", "rex", "--json")
	if code != 5 || out != "" || !strings.Contains(stderr, `"job_id":`) || !strings.Contains(stderr, "different host") || waits.Load() != 1 || mutations.Load() != 1 {
		t.Fatalf("exit %d %s %s, %d waits %d mutations", code, out, stderr, waits.Load(), mutations.Load())
	}
}

func TestRecoveryPartial(t *testing.T) {
	ts := startServer(t)
	run := compiledCLI(t, ts.Socket)
	t.Setenv("HOME", t.TempDir())
	home := serveTools(t, ts)
	if err := os.WriteFile(filepath.Join(home, "partial"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	out, stderr, code := run(t, "tools", "update", "--json")
	var before job.Waited
	oneLine(t, out, &before)
	if code != 8 || before.State != job.Failed || !strings.Contains(out, "go install failed") || !strings.Contains(string(before.Result), "20.1") {
		t.Fatal(out, stderr)
	}
	ts.Stop(t)
	data, err := os.ReadFile(filepath.Join(ts.Dir, "jobs.json"))
	if err != nil || strings.Contains(string(data), "go install failed") {
		t.Fatalf("history contains diagnostics or unavailable: %v", err)
	}
	next := testserver.StartWith(t, testserver.Options{Dir: ts.Dir})
	out, stderr, code = run(t, "job", "wait", before.JobID, "--json")
	var after job.Waited
	oneLine(t, out, &after)
	if code != 8 || !after.Done || after.State != job.Failed || !after.LogsUnavailable || after.HostID != before.HostID || after.JobID != before.JobID {
		t.Fatal(out, stderr)
	}
	testutil.SameJSON(t, "partial effects", after.Result, string(before.Result))
	reply := peerPOST(t, "unix://"+next.Socket, "job.wait", fmt.Sprintf(`{"job_id":%q}`, before.JobID))
	testutil.SameJSON(t, "restored failure", reply.Result, out)
}

func shortReconnect(t *testing.T, normal, reboot time.Duration) {
	previous, previousReboot := reconnectLimit, rebootReconnectLimit
	t.Cleanup(func() { reconnectLimit, rebootReconnectLimit = previous, previousReboot })
	reconnectLimit, rebootReconnectLimit = normal, reboot
}

// A reboot command can return before the service manager stops Atelier.
// Keep the original CLI waiting through grace expiry and a slow restart.
func TestRecoverySlowBoot(t *testing.T) {
	shortReconnect(t, 200*time.Millisecond, 4*time.Second)
	image := "sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, digest string
		exit         int
		json         bool
	}{
		{"verified", image, 0, false},
		{"mismatch", "sha256:" + strings.Repeat("b", 64), 8, false},
		{"verified JSON", image, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			launch := func(dir, boot string, f *fakeOS) *testserver.Server {
				return testserver.StartWith(t, testserver.Options{Dir: dir, Configure: func(s *server.Server) {
					osapi.Register(s, osapi.Config{Available: func() bool { return true }, Runner: f.runner, BootID: func() string { return boot }, RebootGrace: 10 * time.Millisecond, RebootWindow: 8 * time.Second})
				}})
			}
			fake := updatableOS()
			fake.steps[downloadOnly] = osStep{then: strings.ReplaceAll(bootcJSON("stable", "v1", "v2", true, ""), "sha256:0123", image)}
			fake.steps[applyStaged+" --apply"] = osStep{lines: []string{"Rebooting..."}}
			first := launch("", "old", fake)
			host := "unix://" + first.Socket
			args := []string{"--endpoint", host, "os", "update", "--reboot=true"}
			if tc.json {
				args = append(args, "--json")
			}
			var out, stderr lockedBuffer
			done := make(chan error, 1)
			ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
			defer cancel()
			go func() { done <- run(ctx, args, strings.NewReader(""), &out, &stderr) }()
			var id string
			testutil.WaitFor(t, 2*time.Second, func() bool {
				jobs := first.Jobs().List(job.Running)
				if len(jobs) != 1 || jobs[0].Progress == nil || !tc.json && !strings.Contains(out.String(), "Rebooting...") {
					return false
				}
				id = jobs[0].JobID
				return true
			})
			first.Stop(t)
			select {
			case err := <-done:
				t.Fatalf("premature verdict %v %s %s", err, out.String(), stderr.String())
			case <-time.After(350 * time.Millisecond):
			}
			after := updatableOS()
			after.status = strings.ReplaceAll(bootcJSON("stable", "v2", "", false, "v1"), "sha256:0123", tc.digest)
			launch(first.Dir, "new", after)
			err := <-done
			if tc.exit == 0 && err != nil || tc.exit != 0 && err != (exitError{tc.exit}) {
				t.Fatalf("exit %v %s %s", err, out.String(), stderr.String())
			}
			reply := peerPOST(t, host, "job.wait", fmt.Sprintf(`{"job_id":%q,"timeout":"0s"}`, id))
			var got job.Waited
			if json.Unmarshal(reply.Result, &got) != nil || !got.Done || got.Verification == nil || got.Verification.ObservedDigest != tc.digest || jobExit(got.State) != tc.exit {
				t.Fatal(string(reply.Result))
			}
			if tc.json {
				testutil.SameJSON(t, "same result", reply.Result, out.String())
			} else if strings.Count(out.String(), "Rebooting...") != 1 || !strings.Contains(out.String(), id) {
				t.Fatal(out.String())
			}
			if len(fake.changes()) != 2 || len(after.changes()) != 0 {
				t.Fatal("unexpected replay")
			}
		})
	}
}

func TestRecoveryWaitOutages(t *testing.T) {
	shortReconnect(t, 280*time.Millisecond, time.Second)
	for _, stable := range []bool{false, true} {
		ts := startServer(t)
		serveServices(t, ts, &fakeSystemd{})
		var waits, changes atomic.Int32
		proxy := recoveryProxy(t, ts, func(w http.ResponseWriter, r *http.Request, method string, next http.Handler) {
			switch method {
			case "service.restart":
				changes.Add(1)
			case "job.wait":
				switch waits.Add(1) {
				case 1:
					panic(http.ErrAbortHandler)
				case 2:
					if stable {
						time.Sleep(350 * time.Millisecond)
					}
					panic(http.ErrAbortHandler)
				}
			}
			next.ServeHTTP(w, r)
		})
		out, stderr, code := cli(t, "", "--endpoint", proxy.host, "service", "restart", "rex", "--json")
		if changes.Load() != 1 || stable && (code != 0 || waits.Load() != 3) || !stable && (code != 7 || waits.Load() != 2) {
			t.Fatalf("stable %v exit %d waits %d %s %s", stable, code, waits.Load(), out, stderr)
		}
	}
}

func TestRecoveryTextWaitDeadline(t *testing.T) {
	saved := osWait
	t.Cleanup(func() { osWait = saved })
	osWait = 150 * time.Millisecond
	ts := startServer(t)
	fake := updatableOS()
	step := fake.steps[downloadOnly]
	step.untilCanceled = true
	fake.steps[downloadOnly] = step
	osapi.Register(ts.Server, osapi.Config{Available: func() bool { return true }, Runner: fake.runner})
	out, stderr, code := cli(t, "", "--endpoint", "unix://"+ts.Socket, "os", "update")
	if code != 10 || !strings.Contains(stderr, "still running") || !strings.Contains(out, "Started") || len(ts.Jobs().List(job.Running)) != 1 {
		t.Fatalf("exit %d %s %s", code, out, stderr)
	}
}

func TestRecoveryLogIdentity(t *testing.T) {
	ts := startServer(t)
	s, err := ts.Jobs().Start("test.stream", func(ctx context.Context, o *job.Job) (any, error) { <-ctx.Done(); return nil, ctx.Err() })
	if err != nil {
		t.Fatal(err)
	}
	for _, interrupt := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		var reads atomic.Int32
		proxy := recoveryProxy(t, ts, func(w http.ResponseWriter, r *http.Request, method string, next http.Handler) {
			if method == "job.get" {
				reads.Add(1)
				panic(http.ErrAbortHandler)
			}
			if method == "server.status" && reads.Load() > 0 {
				if interrupt {
					cancel()
					<-r.Context().Done()
					return
				}
				rec := httptest.NewRecorder()
				next.ServeHTTP(rec, r)
				fmt.Fprint(w, strings.ReplaceAll(rec.Body.String(), s.HostID, "another-host"))
				return
			}
			next.ServeHTTP(w, r)
		})
		var out, stderr strings.Builder
		err := run(ctx, []string{"--endpoint", proxy.host, "job", "logs", s.JobID, "-f", "--json"}, strings.NewReader(""), &out, &stderr)
		cancel()
		expected := 5
		if interrupt {
			expected = 7
		}
		if err != (exitError{expected}) || reads.Load() != 1 {
			t.Fatalf("exit %v %s %s", err, out.String(), stderr.String())
		}
		for _, field := range []string{`"job_id":"` + s.JobID + `"`, `"host_id":"` + s.HostID + `"`, `"target":"` + proxy.host + `"`} {
			if !strings.Contains(stderr.String(), field) {
				t.Fatal(stderr.String())
			}
		}
	}
}

func TestRecoveryFleetFirstReply(t *testing.T) {
	for _, hop := range []string{"peer", "relay"} {
		t.Run(hop, func(t *testing.T) {
			peer := startServer(t)
			serveServices(t, peer, &fakeSystemd{})
			var mutations, relays atomic.Int32
			drop := func(ts *testserver.Server, methodName string, count *atomic.Int32, lose bool) string {
				return recoveryProxy(t, ts, func(w http.ResponseWriter, r *http.Request, method string, next http.Handler) {
					if method == methodName {
						count.Add(1)
						if lose {
							next.ServeHTTP(httptest.NewRecorder(), r)
							panic(http.ErrAbortHandler)
						}
					}
					next.ServeHTTP(w, r)
				}).host
			}
			target := drop(peer, "service.restart", &mutations, hop == "peer")
			relay := testserver.StartWith(t, testserver.Options{Hostname: "mini"})
			fleet.Register(relay.Server, fleet.Config{Source: func(context.Context) ([]fleet.Peer, error) {
				return []fleet.Peer{{Host: "ws1", Target: target}}, nil
			}})
			host := drop(relay, "host.call", &relays, hop == "relay")
			testutil.WaitFor(t, 5*time.Second, func() bool {
				r := peerPOST(t, host, "host.list", `{"hosts":["ws1"]}`)
				return strings.Contains(string(r.Result), `"status":"online"`)
			})
			args := []string{"--endpoint", host, "--json", "api", "call", "host.call", `{"hosts":["ws1"],"method":"service.restart","params":{"name":"rex"}}`}
			out, stderr, code := cli(t, "", args...)
			list := peer.Jobs().List("")
			if code != 7 || out != "" || relays.Load() != 1 || mutations.Load() != 1 || len(list) != 1 {
				t.Fatalf("%v %d %s %s effects %d", args, code, out, stderr, len(list))
			}
			for _, part := range []string{`"acceptance":"unknown"`, `"target":"ws1"`, `"state_check":"service list"`, "host.call", "job.list", "service.list"} {
				if !strings.Contains(stderr, part) {
					t.Fatal(stderr)
				}
			}
			if hop == "peer" && !strings.Contains(stderr, `"host_id":"`+list[0].HostID+`"`) || hop == "relay" && strings.Contains(stderr, `"host_id":`) {
				t.Fatal(stderr)
			}
		})
	}
}

func TestRecoveryEventSnapshot(t *testing.T) {
	ts := startServer(t)
	fake := updatableOS()
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	fake.steps[applyStaged] = osStep{release: release, err: fmt.Errorf("fake apply failed")}
	osapi.Register(ts.Server, osapi.Config{Available: func() bool { return true }, Runner: fake.runner})
	// Release only after job.get has read the running snapshot. The partial
	// result must therefore arrive in the completion event.
	proxy := recoveryProxy(t, ts, func(w http.ResponseWriter, r *http.Request, method string, next http.Handler) {
		next.ServeHTTP(w, r)
		if method == "job.get" {
			finish()
		}
	})
	out, stderr, code := cli(t, "", "--endpoint", proxy.host, "os", "update")
	list := ts.Jobs().List(job.Failed)
	if code != 8 || len(list) != 1 || list[0].LogLines == 0 {
		t.Fatalf("%d %s %s", code, out, stderr)
	}
	rendered := strings.Join(strings.Fields(out), " ")
	for _, field := range []string{"Started " + list[0].StartedAt.Local().Format(time.RFC3339), "Ended ", fmt.Sprintf("Log lines %d", list[0].LogLines), "v0.9.3"} {
		if !strings.Contains(rendered, field) {
			t.Fatalf("missing %q in %s", field, out)
		}
	}
}

func TestRecoveryFleetShutdown(t *testing.T) {
	t.Run("before dispatch", func(t *testing.T) { testFleetShutdown(t, "server.status") })
	t.Run("after acceptance", func(t *testing.T) { testFleetShutdown(t, "service.restart") })
}

// Hold the peer's reply until shutdown cancels the relay's outgoing call.
func testFleetShutdown(t *testing.T, hold string) {
	t.Setenv("HOME", t.TempDir())
	peer := startServer(t)
	serveServices(t, peer, &fakeSystemd{})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	held := make(chan struct{})
	var armed atomic.Bool
	var requests atomic.Int32
	target := recoveryProxy(t, peer, func(w http.ResponseWriter, r *http.Request, method string, next http.Handler) {
		if method == "service.restart" {
			requests.Add(1)
		}
		if method != hold || !armed.Swap(false) {
			next.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(httptest.NewRecorder(), r)
		close(held)
		select {
		case <-r.Context().Done():
		case <-ctx.Done():
		}
	})
	relay := testserver.StartWith(t, testserver.Options{Hostname: "mini"})
	fleet.Register(relay.Server, fleet.Config{Source: func(context.Context) ([]fleet.Peer, error) {
		return []fleet.Peer{{Host: "ws1", Target: target.host}}, nil
	}})
	host := "unix://" + relay.Socket
	testutil.WaitFor(t, 5*time.Second, func() bool {
		r := peerPOST(t, host, "host.list", `{"hosts":["ws1"]}`)
		return strings.Contains(string(r.Result), `"status":"online"`)
	})
	// Let initial discovery finish before intercepting the identity check.
	armed.Store(true)
	var out, stderr strings.Builder
	done := make(chan error, 1)
	go func() {
		args := []string{"--endpoint", host, "--json", "api", "call", "host.call", `{"hosts":["ws1"],"method":"service.restart","params":{"name":"rex"}}`}
		done <- run(ctx, args, strings.NewReader(""), &out, &stderr)
	}()
	select {
	case <-held:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	relay.Stop(t)
	err := <-done
	jobs := peer.Jobs().List("")
	if err != (exitError{7}) || out.Len() != 0 {
		t.Fatalf("exit %v, %d dispatches, %d jobs, stdout %s stderr %s", err, requests.Load(), len(jobs), out.String(), stderr.String())
	}
	var reply struct{ Error rpc.Error }
	oneLine(t, stderr.String(), &reply)
	data := reply.Error.Data
	if data.Code != rpc.CodeUnavailable || data.JobID != "" {
		t.Fatal(stderr.String())
	}
	if hold == "server.status" {
		if requests.Load() != 0 || len(jobs) != 0 || data.Acceptance != "" || strings.Contains(reply.Error.Message, "acceptance unknown") {
			t.Fatalf("before dispatch: %d requests, %d jobs, %s", requests.Load(), len(jobs), stderr.String())
		}
		return
	}
	if requests.Load() != 1 || len(jobs) != 1 {
		t.Fatalf("after acceptance: %d requests, %d jobs", requests.Load(), len(jobs))
	}
	if data.Acceptance != "unknown" || data.Target != "ws1" || data.HostID == "" || data.HostID != jobs[0].HostID || data.StateCheck != "service list" || !strings.Contains(reply.Error.Message, "job.list") || !strings.Contains(reply.Error.Message, "service.list") {
		t.Fatal(stderr.String())
	}
}
