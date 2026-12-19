package mactest

import (
	"context"
	"encoding/json"
	"net/netip"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

func TestSessionPeerBinding(t *testing.T) {
	f, p := appFixture(t)
	var node atomic.Value
	node.Store("nApproved")
	ts := testserver.StartWith(t, testserver.Options{
		Tailscale: func(context.Context) (tailscale.Status, error) {
			return tailscale.Status{BackendState: "Running", Self: &tailscale.Node{ID: "nMac", DNSName: "mini.example.ts.net.", TailscaleIPs: []string{"100.64.0.1"}, UserID: 1}, User: map[string]tailscale.UserProfile{"1": {ID: 1, LoginName: "test"}}}, nil
		},
		WhoIs: func(context.Context, netip.Addr) (tailscale.WhoIs, error) {
			return tailscale.WhoIs{Node: &tailscale.WhoIsNode{StableID: node.Load().(string), Name: "same.example.ts.net.", User: 1}, UserProfile: &tailscale.UserProfile{ID: 1, LoginName: "test"}}, nil
		},
	})
	h := &host{home: f.home, supported: true, verify: f.verify, capacity: f.capacity, cloneFile: fakeClone}
	h.register(ts.Server)
	p.HostID = h.id
	target, err := client.Resolve(t.Context(), "http://"+ts.Tailnet)
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(target).ForHost(h.id)
	defer c.Close()
	policy := policy{HostID: h.id, Base: filepath.Base(f.dest), SessionImage: f.image}
	write(t, f.policyFile, encode(policy))
	if _, err := testclient.Call(t, c, run, encode(p)); err == nil {
		t.Fatal("remote admission without explicit grant")
	}
	policy.Peer = "nApproved"
	write(t, f.policyFile, encode(policy))
	write(t, filepath.Join(f.root, "pause-aqua"), "")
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
	testutil.WaitFor(t, 2*time.Second, func() bool { return !absent(filepath.Join(f.root, "paused")) })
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
	got, e := testclient.Call(t, c, "job.list", "{}")
	if e != nil || strings.Contains(string(got), id) {
		t.Fatalf("list: %s %v", got, e)
	}
	node.Store("nApproved")
	c.Close()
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
		if ev.Topic != job.PrivateTopic || json.Unmarshal(ev.Data, &data) != nil || data.JobID != id {
			t.Fatalf("invalid event %v", ev)
		}
		progress = progress || data.Kind == job.EventProgress
		done = done || data.Kind == job.EventDone && data.State == job.Canceled
	}
	if !progress || !done {
		t.Fatal("missing private progress or terminal event")
	}
	// Use a real authenticated RPC context to exercise transfer policy.
	rpc.Register(ts.Registry(), rpc.Spec{Name: "fixture.copy", Safety: rpc.ReadOnly, Summary: "Fixture path authorization."}, func(ctx context.Context, _ struct{}) (struct{}, error) {
		dir := "atelier-mac-test/evidence"
		zip := "atelier-mac-test/apps/Demo.zip"
		if h.allowCopy(ctx, ts.Jobs(), dir+"/"+id, "nApproved", false, false) || h.allowCopy(ctx, ts.Jobs(), zip, "nApproved", true, true) || !h.allowCopy(ctx, ts.Jobs(), zip, "nApproved", true, false) {
			t.Error("invalid recursive transfer permissions")
		}
		for _, name := range []string{"atelier-mac-test", dir, strings.ToUpper(dir), dir + "/job_unknown", dir + "/" + id + "/checks.json"} {
			if h.allowCopy(ctx, ts.Jobs(), name, "nApproved", false, true) {
				t.Error("accepted", name)
			}
		}
		if h.allowCopy(ctx, ts.Jobs(), dir+"/"+id, "nOther", false, true) || !h.allowCopy(ctx, ts.Jobs(), dir+"/"+id, "nApproved", false, true) {
			t.Error("data peer not bound")
		}
		return struct{}{}, nil
	})
	if _, err := testclient.Call(t, c, "fixture.copy", "{}"); err != nil {
		t.Fatal(err)
	}
}
