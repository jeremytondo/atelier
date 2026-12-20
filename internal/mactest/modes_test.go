package mactest

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
)

// Keep both digests installed throughout. A different manifest and disk
// ensure a preapproved session cannot pass by silently cloning clean.
func approveApp(t *testing.T, f *pullTest, p runParams) runParams {
	t.Helper()
	manifest, err := os.ReadFile(filepath.Join(f.root, "payload/manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	hash := func(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
	updated := strings.Replace(string(manifest), hash("disk"), hash("test"), 1)
	p.Image = imagePrefix + hash(updated)
	p.Permissions = preapproved
	dest := filepath.Join(f.root, "vms", destination(p.Image))
	for _, name := range vmNames {
		data, err := os.ReadFile(filepath.Join(f.dest, name))
		if err != nil {
			t.Fatal(err)
		}
		if name == "disk.img" {
			data = []byte("testpart")
		}
		write(t, filepath.Join(dest, name), string(data))
	}
	write(t, filepath.Join(f.root, destination(p.Image)+".json"), updated)
	write(t, f.policyFile, encode(policyFile{policy: policy{SessionImage: f.image, HostID: f.id, Preapproved: approval{p.Image, p.Artifact.TeamID, p.Artifact.BundleID}}, Sessions: new(true)}))
	write(t, filepath.Join(f.root, "expected-build"), p.Artifact.Build+"\n")
	return p
}

func TestSessionModes(t *testing.T) {
	f, first := appFixture(t)
	f.guard = true
	approved := approveApp(t, f, first)
	first.Network = offline
	for i, p := range []runParams{approved, approved, first} {
		f.image = p.Image
		content := "signed"
		if i == 1 {
			content = "new release"
			p.Artifact = demo(content)
			p.Artifact.Build = "406"
		}
		write(t, filepath.Join(f.home, "atelier-mac-test/apps/Demo.zip"), content)
		write(t, filepath.Join(f.root, "digest"), p.Artifact.SHA256)
		write(t, filepath.Join(f.root, "expected-build"), p.Artifact.Build+"\n")
		raw, e := testclient.Call(t, f.c, "mac_test.select", encode(target{Host: "@self", modeParams: p.modeParams}))
		var got selection
		if e != nil || json.Unmarshal(raw, &got) != nil || got.Selected == nil || got.Selected.Image != p.Image || got.Selected.Permissions != p.mode() || !slices.Equal(got.Selected.Choices, []permissionMode{clean, preapproved}) {
			t.Fatalf("selection %s %v", raw, e)
		}
		// The simulated Tart set command compares all members before boot.
		if err := os.RemoveAll(filepath.Join(f.root, "fake")); err != nil {
			t.Fatal(err)
		}
		prepareFakeApp(t, f)
		disk, err := os.ReadFile(filepath.Join(f.root, "vms", destination(p.Image), "disk.img"))
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(f.root, "payload/disk.img"), string(disk))
		raw, e = testclient.Call(t, f.c, run, encode(p))
		var snap job.Snapshot
		var initial result
		network := standard
		if p.Network == offline {
			network = offline
		}
		if e != nil || json.Unmarshal(raw, &snap) != nil || json.Unmarshal(snap.Result, &initial) != nil || initial.Image != p.Image || initial.Network != network || initial.Permissions != p.mode() {
			t.Fatalf("initial %s %v", raw, e)
		}
		ref := sessionRef{f.id, snap.JobID}
		r := waitReady(t, f.c, ref, 1)
		if r.Network != network || r.Permissions != p.mode() || r.Image != p.Image || r.VerifiedArtifact == nil || *r.VerifiedArtifact != p.Artifact || !slices.Contains(r.Passed, "running_build") || slices.Contains(r.Passed, "app_accessibility") != (p.Permissions == preapproved) {
			t.Fatal(encode(r))
		}
		action(t, f.c, "stop", actionParams{ref, 1})
		done, r := f.waitSession(t, snap.JobID)
		if done.State != job.Succeeded || !r.Clean || !absent(f.workspace) {
			t.Fatal(string(done.Result))
		}
	}
	log, _ := os.ReadFile(filepath.Join(f.root, "calls"))
	if strings.Count(string(log), "run --no-audio --no-clipboard --no-graphics probe\n") != 2 || strings.Count(string(log), "run --net-fd=3 --no-audio --no-clipboard --no-graphics probe\n") != 1 || strings.Count(string(log), "/usr/local/libexec/atelier-test-accessibility") != 2 {
		t.Fatal("wrong boot or grant checks")
	}
}

func TestRejectSessionMode(t *testing.T) {
	f, p := appFixture(t)
	reject := func(q runParams) {
		t.Helper()
		if _, e := testclient.Call(t, f.c, run, encode(q)); e == nil || !absent(filepath.Join(f.root, "calls")) || !absent(f.workspace) {
			t.Fatal("unsafe start", q)
		}
	}
	p.Permissions = preapproved
	reject(p)
	a := approveApp(t, f, p)
	reject(p)
	for _, change := range []func(*runParams){
		func(q *runParams) { q.Artifact.TeamID = "ABCDEFGHIJ" },
		func(q *runParams) { q.Artifact.BundleID = "com.example.Other" },
		func(q *runParams) { q.Permissions = "" },
		func(q *runParams) { q.Network = "off" },
		func(q *runParams) { q.Permissions = "approved" },
	} {
		q := a
		change(&q)
		reject(q)
	}
	write(t, f.policyFile, encode(policyFile{policy: policy{SessionImage: f.image, HostID: f.id, Preapproved: approval{f.image, a.Artifact.TeamID, a.Artifact.BundleID}}, Sessions: new(true)}))
	reject(p)
}

func TestMissingAppGrant(t *testing.T) {
	for _, flag := range []string{"no-grant", "wrong-grant", "grant-prompt"} {
		t.Run(flag, func(t *testing.T) {
			f, p := appFixture(t)
			p = approveApp(t, f, p)
			f.image = p.Image
			write(t, filepath.Join(f.root, "payload/disk.img"), "testpart")
			write(t, filepath.Join(f.root, flag), "")
			snap, r := f.waitSession(t, testclient.StartJob(t, f.c, run, encode(p)))
			if snap.State != job.Failed || r.Failed != "app_accessibility" || !r.Clean || r.Session.Ready || !absent(f.workspace) || !slices.Contains(r.Passed, "peekaboo_permissions") || snap.Error == nil || !strings.Contains(snap.Error.Message, "Accessibility") || !strings.Contains(snap.Error.Message, "offline") || strings.Contains(encode(snap), "sensitive-") {
				t.Fatalf("%s %v", snap.Result, snap.Error)
			}
		})
	}
}

func TestGuestModeDiscovery(t *testing.T) {
	f := sessionFixture(t)
	raw, e := testclient.Call(t, f.c, "help.method", `{"method":"mac_test.start"}`)
	var doc rpc.MethodDoc
	if e != nil || json.Unmarshal(raw, &doc) != nil || !doc.Available || !strings.Contains(string(raw), `"enum":["standard","offline"]`) || !strings.Contains(string(raw), `"enum":["clean","preapproved"]`) {
		t.Fatalf("discovery %s %v", raw, e)
	}
}
