package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/miseapi"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

func fleetCoordinator(t *testing.T, dir string, source fleet.Source) *testserver.Server {
	t.Helper()
	local := testserver.StartWith(t, testserver.Options{Hostname: "mini", Dir: dir})
	fleet.Register(local.Server, fleet.Config{Source: source})
	testutil.WaitFor(t, 5*time.Second, func() bool {
		raw := peerPOST(t, "unix://"+local.Socket, "host.list", "{}").Result
		var l fleet.Inventory
		if json.Unmarshal(raw, &l) != nil || len(l.Hosts) == 0 {
			return false
		}
		for _, m := range l.Hosts {
			if m.Status != fleet.Online && m.Status != fleet.Offline {
				return false
			}
		}
		return true
	})
	return local
}

func fleetPlan(t *testing.T, target string) fleet.Preview {
	t.Helper()
	t.Setenv("ATELIER_SOCKET", strings.TrimPrefix(target, "unix://"))
	out, err, code := cli(t, "", "tools", "update", "node", "go", "--host", "dev", "--host", "sleep", "--preview", "--json")
	var p fleet.Preview
	if code != 0 || json.Unmarshal([]byte(out), &p) != nil || p.PreviewID == "" || len(p.Targets) != 2 || !p.Targets[0].Eligible || p.Targets[1].Eligible || p.Targets[1].Reason != "offline" {
		t.Fatalf("preview %d %s %s", code, out, err)
	}
	return p
}

func TestFleetToolConfirmation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, scenario := range []string{"mixed", "pin", "replacement", "drop", "interrupted", "recover_replaced", "during_dispatch", "partial", "expired", "unreachable", "late_pin", "duplicate_node", "self_conflict"} {
		t.Run(scenario, func(t *testing.T) {
			peer := testserver.StartWith(t, testserver.Options{Hostname: "dev"})
			sleep := testserver.StartWith(t, testserver.Options{Hostname: "sleep"})
			home := serveTools(t, peer)
			var sends, reads atomic.Int32
			var wake, replace, interrupt atomic.Bool
			blocked := make(chan struct{}, 1)
			changePin := func() {
				path := filepath.Join(home, ".local", "bin", "mise")
				b, err := os.ReadFile(path)
				if err != nil {
					t.Error(err)
					return
				}
				if err := os.WriteFile(path, []byte(strings.ReplaceAll(string(b), "20", "22")), 0700); err != nil {
					t.Error(err)
				}
			}
			proxy := recoveryProxy(t, peer, func(w http.ResponseWriter, r *http.Request, method string, next http.Handler) {
				switch method {
				case "tools.update":
					sends.Add(1)
					if scenario == "late_pin" {
						changePin()
					}
					if scenario == "drop" || scenario == "during_dispatch" {
						next.ServeHTTP(httptest.NewRecorder(), r)
						if scenario == "during_dispatch" {
							blocked <- struct{}{}
							<-r.Context().Done()
						}
						panic(http.ErrAbortHandler)
					}
				case "job.wait", "job.get":
					reads.Add(1)
					if interrupt.Load() {
						blocked <- struct{}{}
						<-r.Context().Done()
						return
					}
					if scenario == "expired" {
						var req struct{ ID json.RawMessage }
						json.NewDecoder(r.Body).Decode(&req)
						fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32004,"message":"history expired","data":{"code":"not_found"}}}`, req.ID)
						return
					}
				}
				next.ServeHTTP(w, r)
			})
			source := func(context.Context) ([]fleet.Peer, error) {
				id := "node-dev"
				if replace.Load() {
					id = "replacement"
				}
				members := []fleet.Peer{{Host: "dev", NodeID: id, Target: proxy.host}, {Host: "sleep", NodeID: "node-sleep", Offline: !wake.Load(), Target: "unix://" + sleep.Socket}}
				if wake.Load() {
					switch scenario {
					case "duplicate_node":
						members = append(members, fleet.Peer{Host: "copy", NodeID: id, Target: proxy.host})
					case "self_conflict":
						members = append(members, fleet.Peer{Host: "dev", Self: true})
					}
				}
				return members, nil
			}
			local := fleetCoordinator(t, "", source)
			host := "unix://" + local.Socket
			p := fleetPlan(t, host)
			if sends.Load() != 0 {
				t.Fatal("preview changed machine")
			}
			switch scenario {
			case "pin":
				changePin()
			case "replacement":
				replace.Store(true)
			case "partial":
				if err := os.WriteFile(filepath.Join(home, "partial"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			case "interrupted", "recover_replaced":
				interrupt.Store(true)
			case "unreachable":
				proxy.close()
			}
			wake.Store(true)
			args := []string{"tools", "update", "--confirm", p.PreviewID, "--json"}
			if scenario != "mixed" {
				args = append(args, "--no-wait")
			}
			out, stderr, code := cli(t, "", args...)
			var s job.Snapshot
			if json.Unmarshal([]byte(out), &s) != nil || s.JobID == "" || (scenario == "mixed" && code != jobExit(job.Failed)) || (scenario != "mixed" && code != 0) {
				t.Fatalf("confirm %d %s %s", code, out, stderr)
			}
			if r := peerPOST(t, host, "tools.confirm", fmt.Sprintf(`{"preview_id":%q}`, p.PreviewID)); r.Error == nil {
				t.Fatal("duplicate confirmed")
			}
			if interrupt.Load() || scenario == "during_dispatch" {
				select {
				case <-blocked:
				case <-time.After(4 * time.Second):
					t.Fatal("never reached interruption point")
				}
				local.Stop(t)
				interrupt.Store(false)
				local = fleetCoordinator(t, local.Dir, source)
			}
			saved := peerPOST(t, host, "job.wait", fmt.Sprintf(`{"job_id":%q,"timeout":"3s"}`, s.JobID))
			if json.Unmarshal(saved.Result, &s) != nil || !s.Done() {
				t.Fatal(string(saved.Result), saved.Error)
			}
			var u fleet.Upgrade
			if json.Unmarshal(s.Result, &u) != nil || len(u.Targets) != 2 || u.Targets[1].State != "skipped" || u.Targets[1].Reason != "offline" {
				t.Fatal(string(s.Result))
			}
			if scenario == "drop" && (s.State != job.Unknown || s.Error == nil || s.Error.Message != "job outcome could not be verified") {
				t.Fatalf("lost acceptance: %+v", s.Error)
			}
			got := u.Targets[0]
			want := "succeeded"
			count := 1
			switch scenario {
			case "pin", "replacement", "unreachable", "duplicate_node", "self_conflict":
				want = "skipped"
				count = 0
			case "drop", "during_dispatch":
				want = "acceptance_unknown"
			case "expired", "interrupted", "recover_replaced":
				want = "wait_interrupted"
			case "partial", "late_pin":
				want = "failed"
			}
			if len(sleep.Jobs().List("")) != 0 || got.State != want || int(sends.Load()) != count || len(peer.Jobs().List("")) != count {
				t.Fatalf("want %s sends %d got %d %s", want, count, sends.Load(), s.Result)
			}
			if count == 1 && want != "acceptance_unknown" && got.JobID != peer.Jobs().List("")[0].JobID {
				t.Fatal("lost target job")
			}
			if scenario == "partial" && (got.Result == nil || len(got.Result.Upgraded) != 1 || strings.Contains(string(s.Result), "go install failed")) {
				t.Fatal(got)
			}
			if scenario == "late_pin" {
				if _, err := os.Stat(filepath.Join(home, "changed")); !os.IsNotExist(err) {
					t.Fatal("changed after late pin")
				}
			}
			if count == 1 {
				if _, err := peer.Jobs().Await(t.Context(), peer.Jobs().List("")[0].JobID, 3*time.Second); err != nil {
					t.Fatal(err)
				}
			}
			beforeReads := reads.Load()
			if scenario == "recover_replaced" {
				replace.Store(true)
			}
			r := peerPOST(t, host, "job.recover", fmt.Sprintf(`{"job_id":%q}`, s.JobID))
			var recovered fleet.Recovery
			if json.Unmarshal(r.Result, &recovered) != nil || recovered.JobID != s.JobID || int(sends.Load()) != count {
				t.Fatal(string(r.Result), r.Error)
			}
			if want == "acceptance_unknown" && (reads.Load() != 0 || recovered.Targets[0].JobID != "") {
				t.Fatal("guessed target")
			}
			if scenario == "interrupted" && recovered.Targets[0].State != "succeeded" {
				t.Fatal(string(r.Result))
			}
			if scenario == "recover_replaced" && (reads.Load() != beforeReads || recovered.Targets[0].Reason != "membership_changed") {
				t.Fatal("read on replacement", reads.Load(), string(r.Result))
			}
			if scenario == "expired" && recovered.Targets[0].Reason != "not_found" {
				t.Fatal(string(r.Result))
			}
			if scenario == "mixed" {
				text, err, code := cli(t, "", "--endpoint", host, "job", "get", s.JobID)
				if code != 0 || !strings.Contains(text, got.JobID) || !strings.Contains(text, "20.1") || !strings.Contains(text, "offline") {
					t.Fatal(text, err)
				}
			}
		})
	}
}

// Interrupt the compiled CLI only once it has started waiting for an
// accepted coordinator job. The coordinator and all workers stay alive.
func interruptConfirmation(t *testing.T, local *testserver.Server, previewID string) (string, string) {
	t.Helper()
	waiting := make(chan struct{}, 1)
	proxy := recoveryProxy(t, local, func(w http.ResponseWriter, r *http.Request, method string, next http.Handler) {
		if method == "job.wait" {
			waiting <- struct{}{}
			<-r.Context().Done()
			return
		}
		next.ServeHTTP(w, r)
	})
	binary := buildCLI(t, strings.TrimPrefix(proxy.host, "unix://"))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := binary(ctx, "tools", "update", "--confirm", previewID, "--json")
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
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
	if err := cmd.Wait(); err == nil || cmd.ProcessState.ExitCode() != 7 || stdout.Len() != 0 {
		t.Fatal(err, stdout.String(), stderr.String())
	}
	var interrupted struct {
		Error struct {
			Data struct {
				JobID  string `json:"job_id"`
				HostID string `json:"host_id"`
				Target string
			}
		}
	}
	if json.Unmarshal([]byte(stderr.String()), &interrupted) != nil || interrupted.Error.Data.JobID == "" || interrupted.Error.Data.HostID == "" || interrupted.Error.Data.Target != "local" {
		t.Fatal(stderr.String())
	}
	return interrupted.Error.Data.JobID, interrupted.Error.Data.HostID
}

// Recover one named subset after the offline member wakes and the
// coordinator restarts. Count incoming requests even when refused.
func TestFleetSubsetAfterInterrupt(t *testing.T) {
	dev := testserver.StartWith(t, testserver.Options{Hostname: "dev"})
	sleep := testserver.StartWith(t, testserver.Options{Hostname: "sleep"})
	home := serveTools(t, dev)
	sleepingHome := serveTools(t, sleep)
	var sent, deferred atomic.Int32
	track := func(peer *testserver.Server, count *atomic.Int32) string {
		return recoveryProxy(t, peer, func(w http.ResponseWriter, r *http.Request, method string, next http.Handler) {
			if method == "tools.update" {
				count.Add(1)
			}
			next.ServeHTTP(w, r)
		}).host
	}
	dest, other := track(dev, &sent), track(sleep, &deferred)
	source := func(asleep bool) fleet.Source {
		return func(context.Context) ([]fleet.Peer, error) {
			return []fleet.Peer{{Host: "dev", NodeID: "nDev", Target: dest}, {Host: "sleep", NodeID: "nSleep", Target: other, Offline: asleep}}, nil
		}
	}
	local := fleetCoordinator(t, "", source(true))
	host := "unix://" + local.Socket
	preview := fleetPlan(t, host)
	if sent.Load() != 0 || deferred.Load() != 0 {
		t.Fatal("preview dispatched a change")
	}
	id, coordinatorID := interruptConfirmation(t, local, preview.PreviewID)
	wait := peerPOST(t, host, "job.wait", fmt.Sprintf(`{"job_id":%q,"timeout":"4s"}`, id))
	var done job.Waited
	var upgrade fleet.Upgrade
	if json.Unmarshal(wait.Result, &done) != nil || done.JobID != id || done.HostID != coordinatorID || !done.Done || done.State != job.Failed || json.Unmarshal(done.Result, &upgrade) != nil || len(upgrade.Targets) != 2 || upgrade.PreviewID != preview.PreviewID {
		t.Fatal(string(wait.Result), wait.Error)
	}
	changed, skipped := upgrade.Targets[0], upgrade.Targets[1]
	if changed.Host != "dev" || changed.Endpoint != dest || changed.HostID != preview.Targets[0].HostID || changed.State != "succeeded" || changed.JobID == "" || skipped.Host != "sleep" || skipped.State != "skipped" || skipped.Reason != "offline" || skipped.JobID != "" {
		t.Fatal(string(done.Result))
	}
	local.Stop(t)
	again := fleetCoordinator(t, local.Dir, source(false))
	host = "unix://" + again.Socket
	members := peerPOST(t, host, "host.list", `{"hosts":["sleep"]}`)
	if !strings.Contains(string(members.Result), `"status":"online"`) {
		t.Fatal(string(members.Result))
	}
	// Compare both original records and the read-only recovery view.
	for _, read := range []struct {
		target, method, id string
		args               []string
		exit               int
	}{
		{host, "job.get", id, []string{"job", "get"}, 0},
		{host, "job.recover", id, []string{"job", "recover"}, 8},
		{dest, "job.get", changed.JobID, []string{"job", "get"}, 0},
	} {
		args := append([]string{"--endpoint", read.target, "--json"}, read.args...)
		args = append(args, read.id)
		if read.method == "job.recover" {
			t.Setenv("ATELIER_SOCKET", again.Socket)
			args = []string{"job", "recover", read.id, "--json"}
		}
		out, detail, code := cli(t, "", args...)
		raw := peerPOST(t, read.target, read.method, fmt.Sprintf(`{"job_id":%q}`, read.id))
		if code != read.exit || detail != "" || raw.Error != nil {
			t.Fatal(args, code, out, detail, raw.Error)
		}
		testutil.SameJSON(t, read.method, []byte(out), string(raw.Result))
		if read.method == "job.recover" {
			var view fleet.Recovery
			if json.Unmarshal(raw.Result, &view) != nil || view.JobID != id {
				t.Fatal(out)
			}
			got, _ := json.Marshal(view.Upgrade)
			testutil.SameJSON(t, "recovered selection", got, string(done.Result))
			continue
		}
		var record job.Snapshot
		if json.Unmarshal(raw.Result, &record) != nil || record.JobID != read.id {
			t.Fatal(out)
		}
		if read.target == host {
			if record.HostID != coordinatorID || record.State != job.Failed {
				t.Fatal(out)
			}
			testutil.SameJSON(t, "restored selection", record.Result, string(done.Result))
		} else {
			if record.HostID != changed.HostID || record.State != job.Succeeded {
				t.Fatal(out)
			}
			effects, _ := json.Marshal(changed.Result)
			testutil.SameJSON(t, "target effects", record.Result, string(effects))
		}
	}
	calls, err := os.ReadFile(filepath.Join(home, "calls"))
	if err != nil || strings.Count(string(calls), "--yes upgrade") != 1 || sent.Load() != 1 || deferred.Load() != 0 {
		t.Fatalf("dispatches %d/%d: %s %v", sent.Load(), deferred.Load(), calls, err)
	}
	if _, err := os.Stat(filepath.Join(home, "changed")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(sleepingHome, "changed")); !os.IsNotExist(err) {
		t.Fatal("sleeping peer changed", err)
	}
	t.Log("simulated upgrade: one dev dispatch and install, zero to sleep after wake, both job records agree")
}

// A real signal to the retained CLI process must leave the accepted
// coordinator job alone. The two fake mise homes have different pins.
func TestFleetInterruptedCLI(t *testing.T) {
	peer := testserver.StartWith(t, testserver.Options{Hostname: "dev"})
	there := serveTools(t, peer)
	path := filepath.Join(there, ".local", "bin", "mise")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.ReplaceAll(string(b), "20", "22")), 0700); err != nil {
		t.Fatal(err)
	}
	local := fleetCoordinator(t, "", func(context.Context) ([]fleet.Peer, error) {
		return []fleet.Peer{{Host: "mini", Self: true, NodeID: "nMini"}, {Host: "dev", NodeID: "nDev", Target: "unix://" + peer.Socket}, {Host: "sleep", NodeID: "nSleep", Offline: true}}, nil
	})
	here := serveTools(t, local)
	host := "unix://" + local.Socket
	var p fleet.Preview
	// Even a read-only client without a revision sees the coordinator's
	// eligibility for self. Confirmation still needs an explicit revision.
	r := peerPOSTRevision(t, host, "tools.preview", `{"hosts":["@all"],"tools":["node","go"]}`)
	if json.Unmarshal(r.Result, &p) != nil || len(p.Targets) != 3 || !p.Targets[0].Eligible || !p.Targets[1].Eligible || p.Targets[0].Tools[1].Requested != "22" || p.Targets[1].Tools[1].Requested != "20" {
		t.Fatalf("%s %v", r.Result, r.Error)
	}
	if r := peerPOSTRevision(t, host, "tools.confirm", fmt.Sprintf(`{"preview_id":%q}`, p.PreviewID)); r.Error == nil {
		t.Fatal("missing revision accepted")
	}
	id, coordinatorID := interruptConfirmation(t, local, p.PreviewID)
	wait := peerPOST(t, host, "job.wait", fmt.Sprintf(`{"job_id":%q,"timeout":"4s"}`, id))
	var done job.Waited
	var u fleet.Upgrade
	if json.Unmarshal(wait.Result, &done) != nil || done.HostID != coordinatorID || done.State != job.Failed || !done.Done || json.Unmarshal(done.Result, &u) != nil || len(u.Targets) != 3 || u.Targets[0].State != "succeeded" || u.Targets[1].State != "succeeded" || u.Targets[2].State != "skipped" {
		t.Fatal(string(wait.Result))
	}
	t.Setenv("ATELIER_SOCKET", local.Socket)
	for _, cmd := range [][]string{{"job", "get"}, {"job", "recover"}} {
		args := append([]string{"--endpoint", host}, cmd...)
		args = append(args, id)
		if cmd[1] == "recover" {
			args = []string{"job", "recover", id}
		}
		text, err, code := cli(t, "", args...)
		want := 0
		if cmd[1] == "recover" {
			want = jobExit(job.Failed)
		}
		if code != want || !strings.Contains(text, "job get "+u.Targets[1].JobID) {
			t.Fatal(code, text, err)
		}
	}
	for _, home := range []string{here, there} {
		calls, err := os.ReadFile(filepath.Join(home, "calls"))
		if err != nil || strings.Count(string(calls), "--yes upgrade") != 1 || strings.Contains(string(calls), "--bump") {
			t.Fatal(string(calls), err)
		}
	}
	for target, allowed := range map[string]string{host: "20.1", "unix://" + peer.Socket: "22.1"} {
		if raw := peerPOST(t, target, "tools.status", `{}`).Result; !strings.Contains(string(raw), `"allowed":"`+allowed+`"`) {
			t.Fatal(string(raw))
		}
	}
	if out, err, code := cli(t, "", "job", "recover", u.Targets[1].JobID); code != 2 || !strings.Contains(err, "is tools.update") || strings.Contains(err, "job.wait") {
		t.Fatal(out, err, code)
	}
	// A second preview of those tools accounts for two current hosts.
	text, errText, code := cli(t, "", "tools", "update", "--preview", "--host", "dev", "--host", "mini")
	if code != 0 || strings.Count(text, "eligible=false  current") != 2 || !strings.Contains(text, "--confirm preview_") {
		t.Fatal(text, errText)
	}
	var plan fleet.Preview
	if json.Unmarshal(peerPOST(t, host, "tools.preview", `{"hosts":["dev","mini"]}`).Result, &plan) != nil {
		t.Fatal("preview")
	}
	out, detail, code := cli(t, "", "tools", "update", "--confirm", plan.PreviewID, "--json")
	var current job.Snapshot
	if code != 0 || json.Unmarshal([]byte(out), &current) != nil {
		t.Fatal(code, out, detail)
	}
	out, detail, code = cli(t, "", "job", "recover", current.JobID, "--json")
	if code != 0 || strings.Count(out, `"state":"unchanged"`) != 2 {
		t.Fatal(code, out, detail)
	}
}

// Kill only the child coordinator process, after one accepted job and
// while another acceptance reply is withheld. No shutdown hook can save
// the state being asserted after restart.
func TestFleetCrashRecovery(t *testing.T) {
	source := func(a, b string) fleet.Source {
		return func(context.Context) ([]fleet.Peer, error) {
			return []fleet.Peer{{Host: "a", NodeID: "nA", Target: a}, {Host: "b", NodeID: "nB", Target: b}, {Host: "sleep", Offline: true}}, nil
		}
	}
	if dir := os.Getenv("ATELIER_FIXTURE_COORDINATOR"); dir != "" {
		fleetCoordinator(t, dir, source(os.Getenv("ATELIER_FIXTURE_A"), os.Getenv("ATELIER_FIXTURE_B")))
		if err := os.WriteFile(filepath.Join(dir, "ready"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		<-time.After(30 * time.Second)
		return
	}
	dir := testutil.SocketDir(t)
	a, b := testserver.Start(t), testserver.Start(t)
	serveTools(t, a)
	serveTools(t, b)
	var sends atomic.Int32
	held := make(chan struct{}, 1)
	proxy := func(peer *testserver.Server, hold bool) string {
		return recoveryProxy(t, peer, func(w http.ResponseWriter, r *http.Request, method string, next http.Handler) {
			if method == "tools.update" {
				sends.Add(1)
				if hold {
					next.ServeHTTP(httptest.NewRecorder(), r)
					held <- struct{}{}
					<-r.Context().Done()
					return
				}
			}
			next.ServeHTTP(w, r)
		}).host
	}
	first, second := proxy(a, false), proxy(b, true)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(binary, "-test.run=^TestFleetCrashRecovery$")
	child.Env = []string{"HOME=" + dir, "ATELIER_FIXTURE_COORDINATOR=" + dir, "ATELIER_FIXTURE_A=" + first, "ATELIER_FIXTURE_B=" + second}
	child.Stdout, child.Stderr = os.Stderr, os.Stderr
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if child.ProcessState == nil {
			child.Process.Kill()
			child.Wait()
		}
	}()
	testutil.WaitFor(t, 8*time.Second, func() bool { _, err := os.Stat(filepath.Join(dir, "ready")); return err == nil })
	host := "unix://" + filepath.Join(dir, "server.sock")
	var preview fleet.Preview
	raw := peerPOST(t, host, "tools.preview", `{"hosts":["a","b","sleep"]}`)
	if json.Unmarshal(raw.Result, &preview) != nil || len(preview.Targets) != 3 || !preview.Targets[0].Eligible || !preview.Targets[1].Eligible {
		t.Fatal(string(raw.Result), raw.Error)
	}
	start := peerPOST(t, host, "tools.confirm", fmt.Sprintf(`{"preview_id":%q}`, preview.PreviewID))
	var accepted job.Snapshot
	if json.Unmarshal(start.Result, &accepted) != nil || accepted.JobID == "" {
		t.Fatal(start.Error)
	}
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("second dispatch missing")
	}
	params := fmt.Sprintf(`{"job_id":%q}`, accepted.JobID)
	testutil.WaitFor(t, 4*time.Second, func() bool {
		var snap job.Snapshot
		var record fleet.Upgrade
		return json.Unmarshal(peerPOST(t, host, "job.get", params).Result, &snap) == nil && json.Unmarshal(snap.Result, &record) == nil && record.Targets[0].JobID != ""
	})
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err == nil {
		t.Fatal("child exited normally")
	}
	fleetCoordinator(t, dir, source(first, second))
	var saved job.Snapshot
	var record fleet.Upgrade
	if json.Unmarshal(peerPOST(t, host, "job.get", params).Result, &saved) != nil || saved.State != job.Unknown || saved.HostID != accepted.HostID || json.Unmarshal(saved.Result, &record) != nil || len(record.Targets) != 3 || record.Targets[0].JobID != a.Jobs().List("")[0].JobID || record.Targets[1].State != "acceptance_unknown" || record.Targets[1].JobID != "" || record.Targets[2].Reason != "offline" {
		t.Fatalf("%+v %s", saved, saved.Result)
	}
	for _, ts := range []*testserver.Server{a, b} {
		list := ts.Jobs().List("")
		if len(list) != 1 {
			t.Fatal(list)
		}
		if s, err := ts.Jobs().Await(t.Context(), list[0].JobID, 3*time.Second); err != nil || s.State != job.Succeeded {
			t.Fatal(s, err)
		}
	}
	var recovered fleet.Recovery
	response := peerPOST(t, host, "job.recover", params)
	if json.Unmarshal(response.Result, &recovered) != nil || recovered.Targets[0].State != "succeeded" || recovered.Targets[1].State != "acceptance_unknown" || sends.Load() != 2 {
		t.Fatal(string(response.Result), response.Error, sends.Load())
	}
}

// The VM accepts a job, then removes its manager grant before returning
// the job ID. Neither a refusal nor the private reply may reach the client.
func TestFleetGrantWithdrawnAfterAcceptance(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fleet.json")
	if err := os.WriteFile(path, []byte(`{"vm_node_id":"vm","vm_tag":"tag:dev","manager_node_id":"mac","manager_user_id":1,"manager_login":"me"}`), 0600); err != nil {
		t.Fatal(err)
	}
	vm := testserver.StartWith(t, testserver.Options{
		FleetPolicyPath: path, Hostname: "dev",
		Tailscale: func(context.Context) (tailscale.Status, error) {
			return tailscale.Status{BackendState: "Running", Self: &tailscale.Node{ID: "vm", Tags: []string{"tag:dev"}}}, nil
		},
		WhoIs: func(context.Context, netip.Addr) (tailscale.WhoIs, error) {
			return tailscale.WhoIs{Node: &tailscale.WhoIsNode{StableID: "mac", User: 1}, UserProfile: &tailscale.UserProfile{ID: 1, LoginName: "me"}}, nil
		},
	})
	home := serveTools(t, vm)
	bin := filepath.Join(home, ".local", "bin", "mise")
	script, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	scriptText := strings.ReplaceAll(string(script), `,"go":{"current":"1.26","requested":"latest","latest":"1.27"}`, "")
	if err := os.WriteFile(bin, []byte(scriptText), 0700); err != nil {
		t.Fatal(err)
	}
	vm.Registry().Remove("tools.update")
	var sends atomic.Int32
	job.RegisterStart[miseapi.Result](vm.Registry(), rpc.Spec{Name: "tools.update", Summary: "Fixture change", Safety: rpc.Mutating}, func(ctx context.Context, p miseapi.UpgradeParams) (job.Snapshot, error) {
		if p.Guard == nil || *p.Guard == "" || len(p.Tools) != 1 || p.Tools[0] != "node" {
			return job.Snapshot{}, errors.New("wrong selection")
		}
		sends.Add(1)
		s, err := vm.Jobs().Start("tools.update", func(context.Context, *job.Job) (any, error) { return nil, nil })
		if e := os.Remove(path); e != nil {
			t.Error(e)
		}
		return s, err
	})
	local := fleetCoordinator(t, "", func(context.Context) ([]fleet.Peer, error) {
		return []fleet.Peer{{Host: "dev", NodeID: "vm", Target: "http://" + vm.Tailnet}}, nil
	})
	host := "unix://" + local.Socket
	var p fleet.Preview
	r := peerPOST(t, host, "tools.preview", `{"hosts":["dev"],"tools":["node"]}`)
	if json.Unmarshal(r.Result, &p) != nil || len(p.Targets) != 1 || !p.Targets[0].Eligible || len(p.Targets[0].Tools) != 1 {
		t.Fatal(string(r.Result), r.Error)
	}
	t.Setenv("ATELIER_SOCKET", local.Socket)
	out, stderr, code := cli(t, "", "tools", "update", "--confirm", p.PreviewID, "--json")
	var s job.Snapshot
	var u fleet.Upgrade
	if json.Unmarshal([]byte(out), &s) != nil || json.Unmarshal(s.Result, &u) != nil || len(u.Targets) != 1 || u.Targets[0].State != "acceptance_unknown" || u.Targets[0].JobID != "" || code != jobExit(job.Unknown) {
		t.Fatalf("got %d %s %s", code, out, stderr)
	}
	if _, _, code = cli(t, "", "job", "recover", s.JobID); code != jobExit(job.Unknown) || sends.Load() != 1 || len(vm.Jobs().List("")) != 1 {
		t.Fatal(code, sends.Load())
	}
}

func TestFleetNamedClone(t *testing.T) {
	peer := testserver.StartWith(t, testserver.Options{Hostname: "dev"})
	serveTools(t, peer)
	source := func(context.Context) ([]fleet.Peer, error) {
		return []fleet.Peer{{Host: "dev", NodeID: "n1", Target: "unix://" + peer.Socket}, {Host: "clone", NodeID: "n2", Target: "unix://" + peer.Socket}}, nil
	}
	local := fleetCoordinator(t, "", source)
	r := peerPOST(t, "unix://"+local.Socket, "tools.preview", `{"hosts":["dev"]}`)
	var p fleet.Preview
	if json.Unmarshal(r.Result, &p) != nil || len(p.Targets) != 1 || p.Targets[0].Eligible || p.Targets[0].Reason != "ambiguous_identity" {
		t.Fatal(string(r.Result), r.Error)
	}
}

func TestFleetJobGuidanceUsesSavedEndpoint(t *testing.T) {
	local := testserver.Start(t)
	dst := "unix://" + local.Socket
	for _, tc := range []struct {
		name, endpoint string
		self           bool
		want           string
	}{
		{"peer_named_local", "http://local.example.ts.net:8443", false, "http://local.example.ts.net:8443"},
		{"self", "local", true, dst},
		{"unknown", "", false, ""},
		{"reserved", "local", false, ""},
		{"malformed", "http://", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := fleet.ListEntry{Self: tc.self, Host: "local", Endpoint: tc.endpoint, HostID: "expected"}
			outcome := fleet.Outcome{Target: fleet.Target{ListEntry: entry}, JobID: "job_peer", State: "succeeded"}
			start, err := local.Jobs().Start("tools.confirm", func(context.Context, *job.Job) (any, error) {
				return fleet.Upgrade{PreviewID: "preview_id", Targets: []fleet.Outcome{outcome}}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if s, err := local.Jobs().Await(t.Context(), start.JobID, 2*time.Second); err != nil || !s.Done() {
				t.Fatal(s, err)
			}
			out, stderr, code := cli(t, "", "--endpoint", dst, "job", "get", start.JobID)
			if code != 0 || !strings.Contains(out, "job_peer") || strings.Contains(out, "atelier --host @self ") {
				t.Fatal(code, out, stderr)
			}
			if tc.want == "" {
				if strings.Contains(out, "atelier -S") {
					t.Fatal(out)
				}
			} else if !strings.Contains(out, "atelier --endpoint "+tc.want+" job get job_peer") || !strings.Contains(out, "atelier --endpoint "+tc.want+" tools status") {
				t.Fatal(out)
			}
		})
	}
}

func TestReviewedToolCommands(t *testing.T) {
	t.Setenv("ATELIER_SOCKET", t.TempDir()+"/missing.sock")
	for _, bad := range []string{"tools update --confirm=", "tools update node --confirm preview_ABC", "tools update --host @self --confirm preview_ABC", "tools update --confirm preview_ABC --preview", "tools update --preview --no-wait", "tools upgrade", "tools update --bump", "tools status bump=true", "job recover job_01J --host mini", "fleet tools preview"} {
		out, detail, code := cli(t, "", append([]string{"--json"}, strings.Fields(bad)...)...)
		if code != 2 || out != "" || !strings.Contains(detail, `"code":"bad_request"`) {
			t.Errorf("%s: %d %s %s", bad, code, out, detail)
		}
	}
}
func TestManualUpgradeHasNoFleetGuard(t *testing.T) {
	ts := startServer(t)
	serveTools(t, ts)
	t.Setenv("ATELIER_SOCKET", ts.Socket)
	for _, args := range [][]string{{"tools", "update", "--help"}, {"__completeNoDesc", "tools", "update", ""}} {
		out, detail, code := cli(t, "", args...)
		if code != 0 || strings.Contains(out, "guard=") {
			t.Fatal(args, code, out, detail)
		}
	}
	out, detail, code := cli(t, "", "tools", "update", "guard=", "--json")
	if code != 2 || out != "" || !strings.Contains(detail, `"code":"bad_request"`) || len(ts.Jobs().List("")) != 0 {
		t.Fatal(code, out, detail)
	}
	for _, params := range []string{`{"guard":""}`, `{"guard":null}`} {
		r := peerPOST(t, "unix://"+ts.Socket, "tools.update", params)
		if r.Error == nil || r.Error.Data.Code != "bad_request" || r.Error.Data.Field != "guard" || len(ts.Jobs().List("")) != 0 {
			t.Fatalf("unsafe guard accepted: %s %s %v", params, r.Result, r.Error)
		}
	}
	raw := peerPOST(t, "unix://"+ts.Socket, "help.method", `{"method":"tools.update"}`)
	if !strings.Contains(string(raw.Result), `"guard":`) {
		t.Fatal("guard lost from RPC", string(raw.Result))
	}
}

func TestFleetUpgradeQuotedCoordinator(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := filepath.Join(testutil.SocketDir(t), "my fleet")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	local := fleetCoordinator(t, dir, func(context.Context) ([]fleet.Peer, error) {
		return []fleet.Peer{{Host: "sleep", NodeID: "sleep", Offline: true}}, nil
	})
	target := "unix://" + local.Socket
	t.Setenv("ATELIER_SOCKET", local.Socket)
	args := []string{"tools", "update"}
	if r := peerPOST(t, target, "tools.confirm", `{"preview_id":""}`); r.Error == nil || r.Error.Data.Code != "bad_request" || r.Error.Data.Field != "preview_id" || len(local.Jobs().List("")) != 0 {
		t.Fatalf("empty confirmation: %s %v", r.Result, r.Error)
	}
	out, stderr, code := cli(t, "", append(args, "--preview", "--host", "sleep")...)
	hint := "atelier --host @self "
	_, id, found := strings.Cut(out, "atelier tools update --confirm ")
	if code != 0 || !found {
		t.Fatal(code, out, stderr)
	}
	out, stderr, code = cli(t, "", append(args, "--confirm", strings.TrimSpace(id), "--no-wait")...)
	if code != 0 || !strings.Contains(out, hint+"job wait ") || !strings.Contains(out, " --timeout 16m") {
		t.Fatal(code, out, stderr)
	}
}

func TestFleetJobGuidanceRejectsControlCharacters(t *testing.T) {
	var out strings.Builder
	peer := fleet.ListEntry{Host: "dev", HostID: "host\x1b[2J", Endpoint: "http://dev:8443"}
	row := fleet.Outcome{Target: fleet.Target{ListEntry: peer, Reason: "error\tline\n"}, State: "unknown", JobID: "job_\x1b[2J"}
	(&globalFlags{}).printFleetOutcomes(&out, fleet.Upgrade{Targets: []fleet.Outcome{row}})
	if strings.ContainsAny(out.String(), "\x1b\t") || strings.Contains(out.String(), "atelier -S") || !strings.Contains(out.String(), `error\x09line\x0a`) {
		t.Fatalf("unsafe guidance %q", out.String())
	}
}

// Execute the bundled walkthrough verbatim except for the two IDs that
// the reader copies from preceding replies. Never run guide text in a shell.
func TestFleetGuide(t *testing.T) {
	dev := testserver.StartWith(t, testserver.Options{Hostname: "dev"})
	serveTools(t, dev)
	local := fleetCoordinator(t, "", func(context.Context) ([]fleet.Peer, error) {
		return []fleet.Peer{{Host: "dev", NodeID: "nDev", Target: "unix://" + dev.Socket}, {Host: "sleep", NodeID: "nSleep", Offline: true}}, nil
	})
	run := compiledCLI(t, local.Socket)
	guide, detail, exit := run(t, "--host", "@self", "skill", "show")
	if exit != 0 {
		t.Fatal(detail)
	}
	_, section, found := strings.Cut(guide, "### One-time fleet tool upgrade")
	_, block, opened := strings.Cut(section, "```sh\n")
	block, _, closed := strings.Cut(block, "\n```")
	if !found || !opened || !closed {
		t.Fatal("missing fleet upgrade walkthrough")
	}
	var lines []string
	for line := range strings.Lines(block) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			lines = append(lines, line)
		}
	}
	var preview fleet.Preview
	var accepted job.Snapshot
	example := func(command string, exit int) string {
		t.Helper()
		if len(lines) == 0 || lines[0] != "atelier "+command {
			t.Fatalf("expected %q next, remaining commands %q", command, lines)
		}
		line := lines[0]
		lines = lines[1:]
		line = strings.NewReplacer("preview_ABC", preview.PreviewID, "job_01J", accepted.JobID).Replace(line)
		out, detail, code := run(t, strings.Fields(line)[1:]...)
		if code != exit || detail != "" {
			t.Fatal(line, code, out, detail)
		}
		return out
	}
	oneLine(t, example("tools update node go --host dev --host sleep --preview --json", 0), &preview)
	if preview.PreviewID == "" || len(preview.Targets) != 2 || !preview.Targets[0].Eligible || preview.Targets[1].Reason != "offline" {
		t.Fatal(preview)
	}
	doc := example("api describe tools.confirm", 0)
	if !strings.Contains(doc, "Available: true") {
		t.Fatal(doc)
	}
	oneLine(t, example("tools update --confirm preview_ABC --no-wait --json", 0), &accepted)
	if accepted.JobID == "" || accepted.State != job.Running || accepted.HostID == "" {
		t.Fatal(accepted)
	}
	for _, out := range []string{example("job wait job_01J --timeout 16m --json", 8), example("job get job_01J --json", 0)} {
		var s job.Snapshot
		oneLine(t, out, &s)
		if s.HostID != accepted.HostID || s.JobID != accepted.JobID || s.State != job.Failed {
			t.Fatal(out)
		}
	}
	var view fleet.Recovery
	oneLine(t, example("job recover job_01J --json", 8), &view)
	if len(lines) != 0 {
		t.Fatalf("untested guide commands %q", lines)
	}
	if view.JobID != accepted.JobID || view.PreviewID != preview.PreviewID || len(view.Targets) != 2 || view.Targets[0].State != "succeeded" || view.Targets[1].State != "skipped" || len(dev.Jobs().List("")) != 1 {
		t.Fatal(view)
	}
}

func TestReviewConsent(t *testing.T) {
	local := fleetCoordinator(t, "", func(context.Context) ([]fleet.Peer, error) { return nil, nil })
	serveTools(t, local)
	t.Setenv("ATELIER_SOCKET", local.Socket)
	old := toolsTerminal
	defer func() { toolsTerminal = old }()
	for _, tc := range []struct {
		tty, json      bool
		answer, marker string
		exit           int
	}{
		{false, true, "y\n", `"confirmation_required":true`, 2},
		{false, false, "yes\n", "confirmation_required", 2},
		{true, false, "n\n", "Proceed? [y/N]", 5},
		{true, false, "", "Proceed? [y/N]", 5},
		{true, false, "y\n", "Coordinator job job_", 0},
	} {
		toolsTerminal = func(any) bool { return tc.tty }
		args := []string{"tools", "update", "--host", "@all"}
		if tc.json {
			args = append(args, "--json")
		}
		out, detail, code := cli(t, tc.answer, args...)
		if tc.tty && strings.Contains(out, "--confirm") || code != tc.exit || !strings.Contains(out, tc.marker) || code != 0 && len(local.Jobs().List("")) > 0 {
			t.Fatalf("%+v: %d %q %q", tc, code, out, detail)
		}
	}
	if len(local.Jobs().List("")) != 2 {
		t.Fatal(local.Jobs().List(""))
	}
}

func TestUnrestrictedLookupIsOptional(t *testing.T) {
	local := fleetCoordinator(t, "", func(context.Context) ([]fleet.Peer, error) { return nil, nil })
	home := serveTools(t, local)
	path := filepath.Join(home, ".local", "bin", "mise")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte(strings.Replace(string(data), "echo 24.1", "exit 1", 1)), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ATELIER_SOCKET", local.Socket)
	out, detail, code := cli(t, "", "tools", "status", "--json")
	if code == 0 || !strings.Contains(out, `"allowed":"20.1","latest":null`) {
		t.Fatal(code, out, detail)
	}
	for _, args := range [][]string{{"tools", "compare", "--all"}, {"tools", "update", "--preview"}, {"tools", "update"}} {
		if out, detail, code := cli(t, "", args...); code != 0 {
			t.Fatal(args, code, out, detail)
		}
	}
	calls, err := os.ReadFile(filepath.Join(home, "calls"))
	if err != nil || strings.Count(string(calls), "latest node") != 1 || strings.Contains(string(calls), "--bump") {
		t.Fatal(string(calls), err)
	}
}

func TestRecoverRevisionNineToolJobs(t *testing.T) {
	src := func(context.Context) ([]fleet.Peer, error) { return nil, nil }
	local := fleetCoordinator(t, "", src)
	start := func(kind string, result any) string {
		saved, err := local.Jobs().Start(kind, func(context.Context, *job.Job) (any, error) { return result, nil })
		if err != nil {
			t.Fatal(err)
		}
		if _, err := local.Jobs().Await(t.Context(), saved.JobID, time.Second); err != nil {
			t.Fatal(err)
		}
		return saved.JobID
	}
	var effect miseapi.Result
	if err := json.Unmarshal([]byte(`{"attempted":true,"upgraded":[{"name":"node","from":"20.0","to":"20.1","requested_before":"20","requested_after":"20"}],"unchanged":[],"unverified":[],"outdated":[]}`), &effect); err != nil {
		t.Fatal(err)
	}
	id := start("mise.upgrade", effect)
	var plan fleet.Upgrade
	if err := json.Unmarshal([]byte(fmt.Sprintf(`{"preview_id":"preview_previous","targets":[{"host":"mini","host_id":%q,"self":true,"endpoint":"local","status":"online","eligible":true,"job_id":%q,"state":"accepted","tools":[{"name":"node","requested":"20","current":"20.0","allowed":"20.1"}]}]}`, local.HostID(), id)), &plan); err != nil {
		t.Fatal(err)
	}
	parent := start("fleet.tools.upgrade", plan)
	local.Stop(t)
	// The original server is still local even after a Tailscale rename.
	again := fleetCoordinator(t, local.Dir, func(context.Context) ([]fleet.Peer, error) {
		return []fleet.Peer{{Host: "renamed", Self: true, NodeID: "new-node"}}, nil
	})
	t.Setenv("ATELIER_SOCKET", again.Socket)
	out, detail, code := cli(t, "", "job", "recover", parent, "--json")
	if code != 0 || !strings.Contains(out, `"state":"succeeded"`) {
		t.Fatal(code, out, detail)
	}
	for jobID, kind := range map[string]string{parent: "fleet.tools.upgrade", id: "mise.upgrade"} {
		out, detail, code := cli(t, "", "job", "get", jobID, "--json")
		if code != 0 || !strings.Contains(out, kind) || jobID == parent && !strings.Contains(out, `"state":"accepted"`) {
			t.Fatal(code, out, detail)
		}
	}
}

func TestDuplicateRequestCannotBeReviewed(t *testing.T) {
	local := fleetCoordinator(t, "", func(context.Context) ([]fleet.Peer, error) { return nil, nil })
	home := serveTools(t, local)
	path := filepath.Join(home, ".local", "bin", "mise")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data = []byte(strings.Replace(string(data), `"node":[`, `"node":[{"version":"22.1","requested_version":"22","installed":true,"active":true},`, 1))
	if err := os.WriteFile(path, data, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ATELIER_SOCKET", local.Socket)
	out, detail, code := cli(t, "", "tools", "status", "node@20")
	if code != 7 || !strings.Contains(out, "20.0") || !strings.Contains(out, "NOTE") || !strings.Contains(out, "multiple") {
		t.Errorf("%d %s %s", code, out, detail)
	}
	var p fleet.Preview
	for _, filter := range []string{"node", "node@20"} {
		out, detail, code = cli(t, "", "tools", "update", filter, "--preview", "--json")
		if code != 0 || json.Unmarshal([]byte(out), &p) != nil || len(p.Targets) != 1 || p.Targets[0].Eligible || p.Targets[0].Reason != "allowed_unknown" {
			t.Fatal(code, out, detail)
		}
	}
	out, detail, code = cli(t, "", "tools", "update", "--confirm", p.PreviewID)
	if code != jobExit(job.Failed) || len(local.Jobs().List("")) != 1 {
		t.Fatal(code, out, detail)
	}
}
