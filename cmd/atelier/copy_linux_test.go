package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/host"
	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/transfer"
)

type copyLab struct {
	root                   string
	peers                  map[string]*tailscale.Node
	servers                map[string]*server.Server
	deny, replace, offline atomic.Bool
}

// Linux routes all of 127/8 locally. Use real sockets and three distinct
// addresses so the bulk listener must see the selected receiver's address.
func newCopyLab(t *testing.T) *copyLab {
	t.Helper()
	lab := &copyLab{root: testutil.SocketDir(t), peers: map[string]*tailscale.Node{}, servers: map[string]*server.Server{}}
	t.Setenv("HOME", lab.root)
	id := make([]byte, 2)
	rand.Read(id)
	for i, name := range []string{"workstation", "vm4", "dev"} {
		ip := fmt.Sprintf("127.%d.%d.%d", id[0], id[1], 10+i)
		lab.peers[name] = &tailscale.Node{ID: "node-" + name, DNSName: name + ".lab.", OS: "linux", Online: true, UserID: 1, TailscaleIPs: []string{ip}}
	}
	user := tailscale.UserProfile{ID: 1, LoginName: "alice"}
	for name, self := range lab.peers {
		home := filepath.Join(lab.root, name)
		for _, dir := range []string{"inbox", "outbox", ".config/atelier"} {
			if err := os.MkdirAll(filepath.Join(home, dir), 0700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(home+"/.config/atelier/transfers.json", []byte(`{"read":["~/outbox","~/inbox"],"write":["~/inbox"]}`), 0600); err != nil {
			t.Fatal(err)
		}
		status := func(context.Context) (tailscale.Status, error) {
			peers := map[string]*tailscale.Node{}
			for k, n := range lab.peers {
				if k != name {
					peers[k] = n
				}
			}
			return tailscale.Status{Self: self, User: map[string]tailscale.UserProfile{"1": user}, Peer: peers, BackendState: "Running"}, nil
		}
		who := func(ctx context.Context, ip netip.Addr) (tailscale.WhoIs, error) {
			id := "control"
			for _, n := range lab.peers {
				if n.TailscaleIPs[0] == ip.String() {
					id = n.ID
				}
			}
			if id == "control" && name == "vm4" && lab.deny.Load() {
				return tailscale.WhoIs{Node: &tailscale.WhoIsNode{StableID: id, User: 2}, UserProfile: &tailscale.UserProfile{ID: 2, LoginName: "mallory"}}, nil
			}
			return tailscale.WhoIs{Node: &tailscale.WhoIsNode{StableID: id, User: 1}, UserProfile: &user}, nil
		}
		srv, err := server.New(server.Config{SocketPath: home + "/server.sock", HostIDPath: home + "/host_id", WhoIs: who, Probes: host.Probes{
			Hostname: func() (string, error) { return name, nil }, VM: func(context.Context) bool { return false }, OSImage: func() (string, bool) { return "", false }, Tailscale: status,
		}})
		if err != nil {
			t.Fatal(err)
		}
		lab.servers[name] = srv
		fleet.Register(srv, fleet.Config{Home: home, Source: func(context.Context) ([]fleet.Peer, error) {
			var found []fleet.Peer
			for k, n := range lab.peers {
				p := fleet.Peer{Host: k, NodeID: n.ID, Self: k == name, Target: "http://" + n.TailscaleIPs[0] + ":8443"}
				if k == "vm4" && name != "vm4" {
					if lab.replace.Load() {
						p.NodeID = "replacement"
					}
					p.Offline = lab.offline.Load()
				}
				found = append(found, p)
			}
			return found, nil
		}})
		if err := srv.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := srv.Shutdown(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	for _, s := range lab.servers {
		testutil.WaitFor(t, 8*time.Second, func() bool {
			raw, err := s.Registry().Call(t.Context(), "host.list", nil)
			var inventory fleet.Inventory
			return err == nil && json.Unmarshal(raw, &inventory) == nil && len(inventory.Hosts) == 3 && !slices.ContainsFunc(inventory.Hosts, func(m fleet.Snapshot) bool { return m.Status != fleet.Online })
		})
	}
	return lab
}

func TestCopy(t *testing.T) {
	l := newCopyLab(t)
	ws, vm := l.root+"/workstation", l.root+"/vm4"
	t.Setenv("ATELIER_SOCKET", ws+"/server.sock")
	t.Chdir(ws + "/inbox")
	const secret = "synthetic-secret-186"
	write := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(path, data string) {
		t.Helper()
		got, err := os.ReadFile(path)
		if err != nil || string(got) != data {
			t.Fatalf("mismatch at %s (%v)", path, err)
		}
	}
	run := func(ok bool, args ...string) string {
		t.Helper()
		out, stderr, code := cli(t, "", append(args, "--json")...)
		if (code == 0) != ok || strings.Contains(out+stderr, secret) {
			t.Fatalf("%v returned %d %s %s", args, code, out, stderr)
		}
		return out + stderr
	}
	write("sample.bin", secret)
	peer := "http://" + l.peers["workstation"].TailscaleIPs[0] + ":8443"
	if r := peerPOST(t, peer, "transfer.start", `{"source":"~/inbox/sample.bin","destination":"vm4:~/inbox/relay"}`); r.Error == nil || r.Error.Data.Code != "refused" {
		t.Fatalf("remote coordinator: %+v", r)
	}
	watchJobs := func(name string) func() {
		watch, stop := context.WithCancel(t.Context())
		t.Cleanup(stop)
		events := l.servers[name].Watch(watch, []string{"job.*"})
		return func() {
			stop()
			count := 0
			for event := range events {
				count++
				if strings.Contains(string(event.Data), secret) {
					t.Fatalf("file data in %s job events", name)
				}
			}
			if count == 0 {
				t.Fatalf("no %s transfer events", name)
			}
		}
	}
	checkEvents := watchJobs("workstation")
	run(true, "cp", "./sample.bin", "vm4:~/inbox/sample.bin")
	check(vm+"/inbox/sample.bin", secret)
	checkEvents()
	run(true, "cp", "vm4:~/inbox/sample.bin", "./returned.bin")
	check("returned.bin", secret)
	write("../outbox/"+secret, secret)
	checkEvents = watchJobs("workstation")
	run(true, "cp", "../outbox/"+secret, "vm4:~/inbox/from-parent")
	check(vm+"/inbox/from-parent", secret)
	run(true, "cp", "vm4:~/inbox/from-parent", "../inbox/"+secret)
	check(secret, secret)
	checkEvents()
	write("../"+secret, "protected")
	if err := os.Symlink(ws, "../outbox/link"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ from, to, reason string }{
		{"../" + secret, "vm4:~/inbox/escape", "source path is not approved"},
		{"vm4:~/inbox/from-parent", "../" + secret, "destination path is not approved"},
		{"../outbox/link/" + secret, "vm4:~/inbox/escape", "source path or tree entry is unsafe"},
		{"../outbox/link/../" + secret, "vm4:~/inbox/escape", "bad_request"},
		{"../missing/../outbox/" + secret, "vm4:~/inbox/escape", "bad_request"},
		{"~/inbox/../outbox/" + secret, "vm4:~/inbox/escape", "bad_request"},
		{"sample.bin", "vm4:~/inbox/../inbox/" + secret, "bad_request"},
	} {
		if out := run(false, "cp", "--overwrite", tc.from, tc.to); !strings.Contains(out, tc.reason) {
			t.Fatalf("expected %s, got %s", tc.reason, out)
		}
	}
	if err := os.MkdirAll(ws+"/outbox/sub", 0700); err != nil {
		t.Fatal(err)
	}
	write("../outbox/cwd-target", "from-outbox")
	write("cwd-target", "from-inbox")
	if err := os.Symlink(ws+"/outbox/sub", "linkdir"); err != nil {
		t.Fatal(err)
	}
	t.Run("symlink cwd resolves parent physically", func(t *testing.T) {
		t.Chdir(ws + "/inbox/linkdir")
		t.Setenv("PWD", ws+"/inbox/linkdir")
		run(true, "cp", "../cwd-target", "vm4:~/inbox/from-linkcwd")
		check(vm+"/inbox/from-linkcwd", "from-outbox")
	})
	if err := os.Remove("linkdir"); err != nil {
		t.Fatal(err)
	}
	check("../"+secret, "protected")
	if _, err := os.Stat(vm + "/inbox/escape"); !os.IsNotExist(err) {
		t.Fatal("escaped through a local path")
	}
	var strict job.Snapshot
	raw := run(true, "api", "call", "transfer.start", `{"source":"~/inbox/../inbox/sample.bin","destination":"vm4:~/inbox/escape"}`)
	if err := json.Unmarshal([]byte(raw), &strict); err != nil {
		t.Fatal(err)
	}
	if out := run(false, "job", "wait", strict.JobID); !strings.Contains(out, `"code":"refused"`) {
		t.Fatalf("RPC path was not refused: %s", out)
	}
	write("returned.bin", "old")
	run(false, "cp", "vm4:~/inbox/sample.bin", "./returned.bin")
	check("returned.bin", "old")
	run(true, "cp", "--overwrite", "vm4:~/inbox/sample.bin", "./returned.bin")
	check("returned.bin", secret)
	if err := os.MkdirAll("tree/nested/empty", 0700); err != nil {
		t.Fatal(err)
	}
	write("tree/nested/a file", secret)
	write("tree/.hidden", "test")
	run(false, "cp", "tree", "vm4:~/inbox/tree")
	run(true, "cp", "-r", "tree", "vm4:~/inbox/tree")
	check(vm+"/inbox/tree/.hidden", "test")
	check(vm+"/inbox/tree/nested/a file", secret)
	if entries, err := os.ReadDir(vm + "/inbox/tree/nested/empty"); err != nil || len(entries) > 0 {
		t.Fatal(entries, err)
	}
	for _, args := range [][]string{
		{"cp", "--overwrite", "sample.bin", "vm4:~/inbox/tree"},
		{"cp", "-r", "--overwrite", "tree", "vm4:~/inbox/sample.bin"},
	} {
		if out := run(false, args...); !strings.Contains(out, "two files or two directories") {
			t.Fatalf("wrong type: %s", out)
		}
	}
	check(vm+"/inbox/sample.bin", secret)
	check(vm+"/inbox/tree/.hidden", "test")
	if err := os.Symlink("nested/a file", "tree/"+secret); err != nil {
		t.Fatal(err)
	}
	checkEvents = watchJobs("workstation")
	out := run(false, "cp", "-r", "tree", "vm4:~/inbox/unsafe")
	if !strings.Contains(out, `"code":"refused"`) || !strings.Contains(out, "source path or tree entry is unsafe") {
		t.Fatalf("missing refusal: %s", out)
	}
	var refusal job.Snapshot
	if err := json.Unmarshal([]byte(out), &refusal); err != nil {
		t.Fatal(err)
	}
	run(true, "job", "logs", refusal.JobID)
	checkEvents()
	if err := os.Remove("tree/" + secret); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(vm, vm+"/inbox/link"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ from, to, reason string }{
		{"sample.bin", "vm4:~/inbox/link/escaped", "destination path or tree entry is unsafe"},
		{"sample.bin", "vm4:~/outbox/forbidden", "destination path is not approved"},
		{"vm4:~/inbox/link/host_id", "read", "source path or tree entry is unsafe"},
		{"vm4:~/inbox/" + secret, "read", "source path or parent is missing"},
		{"sample.bin", "vm4:~/inbox/" + secret + "/file", "destination path or parent is missing"},
	} {
		if out := run(false, "cp", tc.from, tc.to); !strings.Contains(out, `"code":"refused"`) || !strings.Contains(out, tc.reason) {
			t.Fatalf("expected %s, got %s", tc.reason, out)
		}
	}
	policy := vm + "/.config/atelier/transfers.json"
	if err := os.Rename(policy, policy+".disabled"); err != nil {
		t.Fatal(err)
	}
	if out := run(false, "cp", "sample.bin", "vm4:~/inbox/"+secret); !strings.Contains(out, "destination policy is missing or invalid") {
		t.Fatalf("missing policy diagnostic: %s", out)
	}
	if err := os.Rename(policy+".disabled", policy); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(vm + "/escaped"); !os.IsNotExist(err) {
		t.Fatal("escaped")
	}
	l.deny.Store(true)
	if out := run(false, "cp", "sample.bin", "vm4:~/inbox/denied"); !strings.Contains(out, `"code":"refused"`) {
		t.Errorf("authorization failure: %s", out)
	}
	run(true, "cp", "sample.bin", "dev:~/inbox/healthy")
	check(l.root+"/dev/inbox/healthy", secret)
	l.deny.Store(false)
	l.offline.Store(true)
	run(false, "cp", "sample.bin", "vm4:~/inbox/offline")
	l.offline.Store(false)
	l.replace.Store(true)
	run(false, "cp", "sample.bin", "vm4:~/inbox/replaced")
	l.replace.Store(false)
	for _, path := range []string{"inbox/denied", "inbox/replaced", "inbox/offline", "outbox/forbidden"} {
		if _, err := os.Stat(vm + "/" + path); !os.IsNotExist(err) {
			t.Fatalf("unexpected %s", path)
		}
	}
	t.Setenv("ATELIER_SOCKET", l.root+"/dev/server.sock")
	accepted := func(args ...string) string {
		t.Helper()
		var s job.Snapshot
		if err := json.Unmarshal([]byte(run(true, args...)), &s); err != nil || s.HostID != l.servers["dev"].HostID() || s.JobID == "" {
			t.Fatal(err, s)
		}
		return s.JobID
	}
	checkEvents = watchJobs("dev")
	id := accepted("api", "call", "transfer.start", `{"source":"workstation:~/inbox/tree","destination":"vm4:~/inbox/api","recursive":true}`)
	run(true, "job", "wait", id)
	check(vm+"/inbox/api/nested/a file", secret)
	id = accepted("cp", "workstation:~/inbox/sample.bin", "vm4:~/inbox/direct", "--no-wait")
	run(true, "job", "get", id)
	run(true, "job", "wait", id)
	if !strings.Contains(run(true, "job", "logs", id), "directly") {
		t.Fatal("missing transfer log")
	}
	check(vm+"/inbox/direct", secret)
	checkEvents()
	addr := l.peers["workstation"].TailscaleIPs[0] + fmt.Sprintf(":%d", transfer.Port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if out := run(false, "cp", "workstation:~/inbox/sample.bin", "vm4:~/inbox/busy"); !strings.Contains(out, fmt.Sprintf("%d is in use", transfer.Port)) {
		t.Fatalf("missing busy port diagnostic: %s", out)
	}
}

// Exercise cancellation and damage against the live receiver while the
// source is still streaming. The old tree must survive both outcomes.
func TestCopyInterrupted(t *testing.T) {
	l := newCopyLab(t)
	ws, vm := l.root+"/workstation", l.root+"/vm4"
	t.Setenv("ATELIER_SOCKET", l.root+"/dev/server.sock")
	source, dest := ws+"/outbox/tree", vm+"/inbox/tree"
	for _, dir := range []string{source, dest} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(dest+"/previous", []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	large := source + "/large"
	f, err := os.Create(large)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(64 << 20); err != nil {
		t.Fatal(err)
	}
	f.Close()
	start := func() string {
		t.Helper()
		out, stderr, code := cli(t, "", "api", "call", "transfer.start", `{"source":"workstation:~/outbox/tree","destination":"vm4:~/inbox/tree","recursive":true,"overwrite":true}`, "--json")
		var snap job.Snapshot
		if code != 0 || json.Unmarshal([]byte(out), &snap) != nil || snap.JobID == "" {
			t.Fatalf("start %d %s %s", code, out, stderr)
		}
		return snap.JobID
	}
	for _, fault := range []string{"cancel", "damage", "source refusal", "retry"} {
		t.Run(fault, func(t *testing.T) {
			if fault == "source refusal" {
				// After the first file the source hits an unsupported entry and
				// closes the connection without sending the end record.
				if err := os.Symlink(large, source+"/z"); err != nil {
					t.Fatal(err)
				}
				defer os.Remove(source + "/z")
			}
			id := start()
			var staged string
			if fault == "cancel" || fault == "damage" {
				testutil.WaitFor(t, 10*time.Second, func() bool {
					matches, _ := filepath.Glob(vm + "/inbox/.atelier-transfer-*/result/large")
					if len(matches) != 1 {
						return false
					}
					staged = matches[0]
					info, err := os.Stat(staged)
					return err == nil && info.Size() > 0
				})
				if fault == "cancel" {
					if out, stderr, code := cli(t, "", "job", "cancel", id, "--json"); code != 0 {
						t.Fatalf("cancel %d %s %s", code, out, stderr)
					}
				} else {
					f, err := os.OpenFile(staged, os.O_WRONLY, 0)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := f.WriteAt([]byte{1}, 0); err != nil {
						t.Fatal(err)
					}
					f.Close()
				}
			}
			out, stderr, code := cli(t, "", "job", "wait", id, "--json")
			if fault == "source refusal" && !strings.Contains(out, `"code":"refused"`) {
				t.Fatalf("missing source refusal: %s", out)
			}
			if (code == 0) != (fault == "retry") || fault == "damage" && !strings.Contains(out, "checksum mismatch") || fault == "cancel" && !strings.Contains(out, `"state":"canceled"`) {
				t.Fatalf("%s %d %s %s", fault, code, out, stderr)
			}
			testutil.WaitFor(t, 5*time.Second, func() bool { stages, _ := filepath.Glob(vm + "/inbox/.atelier-transfer-*"); return len(stages) == 0 })
			if fault == "retry" {
				info, err := os.Stat(dest + "/large")
				if err != nil || info.Size() != 64<<20 {
					t.Fatal(info, err)
				}
				if _, err := os.Stat(dest + "/previous"); !os.IsNotExist(err) {
					t.Fatal("old contents merged")
				}
			} else {
				data, err := os.ReadFile(dest + "/previous")
				if err != nil || string(data) != "old" {
					t.Fatal("lost previous destination")
				}
				if _, err := os.Stat(dest + "/large"); !os.IsNotExist(err) {
					t.Fatal("partial file visible")
				}
			}
		})
	}
}
