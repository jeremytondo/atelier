package mactest

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

func TestSessionPeerBinding(t *testing.T) {
	f, p := appFixture(t)
	var node atomic.Value
	node.Store("nApproved")
	h := &host{home: f.home, supported: true, verify: f.verify, capacity: f.capacity, cloneFile: fakeClone}
	peers := map[string]*tailscale.Node{
		"nApproved": {ID: "nApproved", Online: true, UserID: 1, TailscaleIPs: []string{"127.0.0.2"}},
		"nOther":    {ID: "nOther", Online: true, UserID: 1, TailscaleIPs: []string{"127.0.0.3"}},
	}
	ts := testserver.StartWith(t, testserver.Options{
		Configure: func(s *server.Server) {
			s.EnableTransfers(f.home)
			h.register(s)
		},
		Tailscale: func(context.Context) (tailscale.Status, error) {
			return tailscale.Status{BackendState: "Running", Self: &tailscale.Node{ID: "nMac", DNSName: "mini.example.ts.net.", TailscaleIPs: []string{"127.0.0.1"}, UserID: 1}, Peer: peers, User: map[string]tailscale.UserProfile{"1": {ID: 1, LoginName: "test"}}}, nil
		},
		WhoIs: func(_ context.Context, ip netip.Addr) (tailscale.WhoIs, error) {
			id := node.Load().(string)
			for _, peer := range peers {
				if peer.TailscaleIPs[0] == ip.String() {
					id = peer.ID
				}
			}
			return tailscale.WhoIs{Node: &tailscale.WhoIsNode{StableID: id, Name: "same.example.ts.net.", User: 1}, UserProfile: &tailscale.UserProfile{ID: 1, LoginName: "test"}}, nil
		},
	})
	p.HostID = h.id
	target, err := client.Resolve(t.Context(), "http://"+ts.Tailnet)
	if err != nil {
		t.Fatal(err)
	}
	target.NodeID = "nMac"
	c := client.New(target).ForHost(h.id)
	defer c.Close()
	grant := policyFile{policy: policy{HostID: h.id, SessionImage: f.image}, Sessions: new(true)}
	write(t, f.policyFile, encode(grant))
	if _, err := testclient.Call(t, c, run, encode(p)); err == nil {
		t.Fatal("remote admission without explicit grant")
	}
	grant.Peer = "nApproved"
	write(t, f.policyFile, encode(grant))

	for _, network := range []networkMode{"", standard} {
		q := p
		q.Network = network
		if _, e := testclient.Call(t, c, run, encode(q)); e == nil || e.Data.Code != rpc.CodeRefused || !strings.Contains(e.Message, "allow_standard_network") {
			t.Fatalf("peer grant alone permitted standard networking: %v", e)
		}
	}
	req := prepareParams{Requirements: Requirements{"demo", []string{"accessibility"}}, HostID: h.id, AppName: p.Artifact.AppName, TeamID: p.Artifact.TeamID, BundleID: p.Artifact.BundleID}
	rawReq, eReq := testclient.Call(t, c, "mac_test.prepare", encode(req))
	var prep pending
	if eReq != nil || json.Unmarshal(rawReq, &prep) != nil || prep.ID == "" {
		t.Fatal("request denied", eReq)
	}
	if _, e := testclient.Call(t, c, attend, encode(requestRef{h.id, prep.ID})); e == nil || e.Data.Code != rpc.CodeRefused {
		t.Fatal("peer could access owner operation")
	}
	node.Store("nOther")
	c.Close()
	for method, data := range map[string]string{"mac_test.prepare": encode(req), "mac_test.inventory": "{}", "mac_test.cancel_preparation": encode(requestRef{h.id, prep.ID})} {
		if _, e := testclient.Call(t, c, method, data); e == nil {
			t.Fatal("other peer accessed", method)
		}
	}
	node.Store("nApproved")
	c.Close()
	if _, e := testclient.Call(t, c, "mac_test.cancel_preparation", encode(requestRef{h.id, prep.ID})); e != nil {
		t.Fatal(e)
	}
	grant.AllowStandardNetwork = true
	write(t, f.policyFile, encode(grant))

	// An authorized legacy fleet follower still subscribes to job.event.
	// Subscribe another principal and an unauthenticated internal watcher too.
	subscribe := func(client *client.Client, topics ...string) *client.Stream {
		stream, err := client.Subscribe(t.Context(), append(topics, "fixture.barrier"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { stream.CloseNow() })
		return stream
	}
	legacy := subscribe(c, job.Topic, job.LogTopic)
	direct := subscribe(c, job.PrivateTopic, job.PrivateLogTopic)
	other := subscribe(testclient.New(t, ts), "job.*")
	watcher := ts.Watch(t.Context(), []string{"job.*", "fixture.barrier"})
	id := testclient.StartJob(t, c, run, encode(p))
	ref := sessionRef{h.id, id}
	waitReady(t, c, ref, 1)
	a := actionParams{ref, 1}
	command := execParams{actionParams: a, Argv: []string{"/bin/echo", "sensitive-remote"}}
	screen := readParams{ref, "guest-01.png", 0}
	params := encode(job.CancelParams{JobID: id})
	node.Store("nOther")
	c.Close()
	for _, n := range []string{"job.get", "job.wait", "job.cancel", run} {
		arg := params
		if n == run {
			arg = encode(p)
		}
		if _, err := testclient.Call(t, c, n, arg); err == nil {
			t.Fatal("foreign access", n)
		}
	}
	for name, arg := range map[string]any{"mac_test.exec": command, "mac_test.stop": a, "mac_test.capture": a, "mac_test.read": screen} {
		if _, err := testclient.Call(t, c, name, encode(arg)); err == nil {
			t.Fatal("foreign access", name)
		}
	}
	got, e := testclient.Call(t, c, "job.list", "{}")
	if e != nil || strings.Contains(string(got), id) {
		t.Fatalf("list: %s %v", got, e)
	}
	node.Store("nApproved")
	c.Close()
	if got := action(t, c, "exec", command); got.Stdout != "sensitive-remote\n" {
		t.Fatal("peer command failed")
	}
	if _, e := testclient.Call(t, c, "job.cancel", params); e != nil {
		t.Fatal(e)
	}
	snap := testclient.Wait(t, c, id)
	var result result
	if snap.State != job.Canceled || json.Unmarshal(snap.Result, &result) != nil || !result.Clean {
		t.Fatalf("owner cancellation: %s", snap.Result)
	}
	if err := ts.Publish("fixture.barrier", struct{}{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for _, s := range []*client.Stream{legacy, other} {
		ev, err := s.Next(ctx)
		if err != nil || ev.Topic != "fixture.barrier" {
			t.Fatalf("private event escaped: %v %v", ev, err)
		}
	}
	if ev := <-watcher; ev.Topic != "fixture.barrier" {
		t.Fatal("internal watcher received private event")
	}
	progress, done := false, false
	for {
		ev, err := direct.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if ev.Topic == "fixture.barrier" {
			break
		}
		var data job.Event
		if strings.Contains(string(ev.Data), "sensitive-remote") || ev.Topic != job.PrivateTopic || json.Unmarshal(ev.Data, &data) != nil || data.JobID != id {
			t.Fatalf("invalid event %v", ev)
		}
		progress = progress || data.Kind == job.EventProgress
		done = done || data.Kind == job.EventDone && data.State == job.Canceled
	}
	if !progress || !done {
		t.Fatal("missing private progress or terminal event")
	}
	// Exercise /transfer up to admission using the same authenticated peer.
	// Never start a bulk connection. Only the initiating peer may distinguish
	// an existing ZIP or a missing evidence directory from a policy denial.
	write(t, filepath.Join(f.home, ".config/atelier/transfers.json"), `{"read":["~/atelier-mac-test","~/ATELIER-MAC-TEST"],"write":["~/atelier-mac-test/apps"]}`)
	check := func(peer, path string, receive, recursive bool, want string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		conn, err := c.Transfer(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.CloseNow()
		req := map[string]any{"Instance": ts.InstanceID(), "Node": "nMac", "Peer": peer, "Path": path, "Receive": receive, "Recursive": recursive}
		if err := wsjson.Write(ctx, conn, req); err != nil {
			t.Fatal(err)
		}
		var msg struct{ Error string }
		if err := wsjson.Read(ctx, conn, &msg); err != nil || msg.Error != want {
			t.Errorf("caller %v peer %s path %s recursive %v: got %q (%v), want %q", node.Load(), peer, path, recursive, msg.Error, err, want)
		}
	}
	zip := "~/atelier-mac-test/apps/Demo.zip"
	dir := "~/atelier-mac-test/evidence/" + id
	// An incomplete legacy selection must not start authorizing ZIPs or
	// sessions just because the server learned to derive a base name.
	write(t, f.policyFile, encode(grant.policy))
	check("nApproved", zip, true, false, "path")
	if _, err := testclient.Call(t, c, run, encode(p)); err == nil {
		t.Fatal("legacy policy without base enabled sessions")
	}
	write(t, f.policyFile, encode(grant))
	check("nApproved", zip, true, false, "exists")
	check("nApproved", zip, true, true, "path")
	if !strings.Contains(string(evidenceFile(t, c, ref, "command-001.json")), "sensitive-remote") {
		t.Fatal("missing retained peer command")
	}
	check("nApproved", dir, false, false, "path")
	check("nApproved", dir+"/checks.json", false, true, "path")
	check("nApproved", "~/atelier-mac-test/evidence", false, true, "path")
	check("nApproved", "~/ATELIER-MAC-TEST/EVIDENCE", false, true, "path")
	check("nApproved", "~/atelier-mac-test/evidence/job_unknown", false, true, "path")
	check("nOther", dir, false, true, "path")
	node.Store("nOther")
	c.Close()
	if _, err := testclient.Call(t, c, "mac_test.read", encode(readParams{ref, "command-001.json", 0})); err == nil {
		t.Fatal("foreign evidence read after teardown")
	}
	check("nOther", zip, true, false, "path")
	check("nOther", filepath.Join(f.home, "atelier-mac-test/apps/Absent.zip"), true, false, "path")
	check("nOther", dir, false, true, "path")
	check("nOther", dir+"/absent/result.json", false, true, "path")
	check("nApproved", dir, false, true, "path")
	if err := os.Rename(filepath.Join(f.home, "atelier-mac-test/evidence", id), filepath.Join(f.home, "retained")); err != nil {
		t.Fatal(err)
	}
	check("nOther", dir, false, true, "path")
	node.Store("nApproved")
	c.Close()
	check("nApproved", dir, false, true, "missing")
}
