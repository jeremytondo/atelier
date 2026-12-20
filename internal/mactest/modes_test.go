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

// Keep the clean digest installed throughout. A different manifest and disk
// ensure a preapproved session cannot pass by silently cloning clean.
func approveApp(t *testing.T, f *pullTest, p runParams) runParams {
	t.Helper()
	return installApproval(t, f, p, "demo", "test")
}

func installApproval(t *testing.T, f *pullTest, p runParams, name, block string) runParams {
	t.Helper()
	manifest, err := os.ReadFile(filepath.Join(f.root, "payload/manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	hash := func(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
	updated := strings.Replace(string(manifest), hash("disk"), hash(block), 1)
	p.Image = imagePrefix + hash(updated)
	p.Permissions = preapproved
	p.Approval = &name
	dest := filepath.Join(f.root, "vms", destination(p.Image))
	for _, name := range vmNames {
		data, err := os.ReadFile(filepath.Join(f.dest, name))
		if err != nil {
			t.Fatal(err)
		}
		if name == "disk.img" {
			data = []byte(block + "part")
		}
		write(t, filepath.Join(dest, name), string(data))
	}
	write(t, filepath.Join(f.root, destination(p.Image)+".json"), updated)
	cfg, ok := f.policy()
	if !ok {
		t.Fatal("invalid fixture policy")
	}
	if cfg.Approvals == nil {
		cfg.Approvals = map[string]approval{}
	}
	cfg.Approvals[name] = approval{p.Image, p.Artifact.TeamID, p.Artifact.BundleID}
	cfg.Base = ""
	write(t, f.policyFile, encode(policyFile{policy: cfg, Sessions: new(true)}))
	write(t, filepath.Join(f.root, "expected-build"), p.Artifact.Build+"\n")
	return p
}

func TestSessionModes(t *testing.T) {
	f, first := appFixture(t)
	f.guard = true
	approved := approveApp(t, f, first)
	second := first
	second.Artifact = demo("different app")
	second.Artifact.TeamID = "BBBBB23456"
	second.Artifact.BundleID = "org.example.Other"
	second.Artifact.AppName = "Other.app"
	second.Artifact.Build = "512"
	second = installApproval(t, f, second, "other", "more")
	// Model the two guest tools in one fake Tart. The host policy and
	// installed VMs remain unchanged across all four runs.
	driver := strings.ReplaceAll(fakeTart, "../vms/golden/$name", "$source/$name")
	other := strings.NewReplacer("12345ABCDE", second.Artifact.TeamID, "com.example.Demo", second.Artifact.BundleID, "Demo App.app", second.Artifact.AppName).Replace(driver)
	write(t, f.tart, fakePull+"if [ \"$(cat ../expected-build)\" = 512 ]; then\n"+other+"\nelse\n"+driver+"\nfi\n")
	for _, q := range []runParams{approved, second} {
		mixed := q
		if q.name() == "demo" {
			mixed.Approval = second.Approval
		} else {
			mixed.Artifact = approved.Artifact
		}
		if _, err := testclient.Call(t, f.c, run, encode(mixed)); err == nil || err.Data.Code != rpc.CodeRefused {
			t.Fatal("cross-app approval accepted")
		}
	}
	first.Network = offline
	for i, p := range []runParams{approved, approved, second, first} {
		f.image = p.Image
		content := "signed"
		if i == 1 {
			content = "new release"
			p.Artifact = demo(content)
			p.Artifact.Build = "406"
		} else if p.name() == "other" {
			content = "different app"
		}
		write(t, filepath.Join(f.home, "atelier-mac-test/apps/Demo.zip"), content)
		write(t, filepath.Join(f.root, "digest"), p.Artifact.SHA256)
		write(t, filepath.Join(f.root, "expected-build"), p.Artifact.Build+"\n")
		raw, e := testclient.Call(t, f.c, "mac_test.select", encode(target{Host: "@self", modeParams: p.modeParams}))
		var got selection
		if e != nil || json.Unmarshal(raw, &got) != nil || got.Selected == nil || got.Selected.Image != p.Image || got.Selected.Permissions != p.mode() || got.Selected.Approval != p.name() || got.Selected.Choices["clean"].Image != first.Image || got.Selected.Choices["demo"].Image != approved.Image || got.Selected.Choices["other"] != (approval{second.Image, second.Artifact.TeamID, second.Artifact.BundleID}) {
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
		if e != nil || json.Unmarshal(raw, &snap) != nil || json.Unmarshal(snap.Result, &initial) != nil || initial.Image != p.Image || initial.Network != network || initial.Permissions != p.mode() || initial.Approval != p.name() {
			t.Fatalf("initial %s %v", raw, e)
		}
		ref := sessionRef{f.id, snap.JobID}
		r := waitReady(t, f.c, ref, 1)
		if r.Network != network || r.Permissions != p.mode() || r.Approval != p.name() || r.Image != p.Image || r.VerifiedArtifact == nil || *r.VerifiedArtifact != p.Artifact || !slices.Contains(r.Passed, "running_build") || slices.Contains(r.Passed, "app_accessibility") != (p.Permissions == preapproved) {
			t.Fatal(encode(r))
		}
		action(t, f.c, "stop", actionParams{ref, 1})
		done, r := f.waitSession(t, snap.JobID)
		if done.State != job.Succeeded || !r.Clean || !absent(f.workspace) {
			t.Fatal(string(done.Result))
		}
	}
	log, _ := os.ReadFile(filepath.Join(f.root, "calls"))
	if strings.Count(string(log), "run --no-audio --no-clipboard --no-graphics probe\n") != 3 || strings.Count(string(log), "run --net-fd=3 --no-audio --no-clipboard --no-graphics probe\n") != 1 || strings.Count(string(log), "/usr/local/libexec/atelier-test-accessibility") != 3 {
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
	p.Approval = new("demo")
	reject(p)
	a := approveApp(t, f, p)
	reject(p)
	for _, change := range []func(*runParams){
		func(q *runParams) { q.Artifact.TeamID = "ABCDEFGHIJ" },
		func(q *runParams) { q.Artifact.BundleID = "com.example.Other" },
		func(q *runParams) { q.Permissions = "" },
		func(q *runParams) { q.Approval = nil },
		func(q *runParams) { q.Approval = new("unavailable") },
		func(q *runParams) { q.Approval = new("clean") },
		func(q *runParams) { q.Network = "off" },
		func(q *runParams) { q.Permissions = "approved" },
	} {
		q := a
		change(&q)
		reject(q)
	}
	write(t, f.policyFile, encode(policyFile{policy: policy{SessionImage: f.image, HostID: f.id, Approvals: map[string]approval{"demo": {f.image, a.Artifact.TeamID, a.Artifact.BundleID}}}, Sessions: new(true)}))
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

func TestInvalidNamedApprovals(t *testing.T) {
	f, p := appFixture(t)
	approved := approveApp(t, f, p)
	a := approval{approved.Image, p.Artifact.TeamID, p.Artifact.BundleID}
	cfg := policyFile{policy: policy{SessionImage: f.image, HostID: f.id}, Sessions: new(true)}
	invalid := func(policy string) {
		t.Helper()
		write(t, f.policyFile, policy)
		raw, err := testclient.Call(t, f.c, "mac_test.ready", "{}")
		var r readiness
		if err != nil || json.Unmarshal(raw, &r) != nil || r.Slots != 0 || r.Image != "" || len(r.Choices) != 0 {
			t.Fatalf("invalid policy did not fail closed: %s", raw)
		}
	}
	for _, name := range []string{"", "clean", "default", "preapproved", "offline", "standard", "Demo", "a b", "../demo", strings.Repeat("a", 33)} {
		cfg.Approvals = map[string]approval{name: a}
		invalid(encode(cfg))
	}
	cfg.Approvals = map[string]approval{"one": a, "two": a}
	invalid(encode(cfg))
	invalid(strings.Replace(encode(cfg), `"two"`, `"one"`, 1))
	for _, bad := range []approval{{f.image, a.TeamID, a.BundleID}, {a.Image, "", a.BundleID}, {a.Image, a.TeamID, ""}, {a.Image, a.TeamID, "not-dotted"}} {
		cfg.Approvals = map[string]approval{"demo": bad}
		invalid(encode(cfg))
	}
	cfg.Approvals = map[string]approval{"demo": a}
	write(t, f.policyFile, encode(cfg))
	for _, method := range []string{"mac_test.ready", "mac_test.select"} {
		for _, params := range []string{`{"permissions":"preapproved"}`, `{"approval":"demo"}`, `{"approval":""}`, `{"permissions":"clean","approval":"demo"}`, `{"permissions":"preapproved","approval":"clean"}`} {
			if _, e := testclient.Call(t, f.c, method, params); e == nil || e.Data.Code != rpc.CodeBadRequest {
				t.Fatalf("%s accepted %s", method, params)
			}
		}
	}
	raw, err := testclient.Call(t, f.c, "mac_test.ready", `{"permissions":"preapproved","approval":"absent"}`)
	var r readiness
	if err != nil || json.Unmarshal(raw, &r) != nil || r.Slots != 0 || r.Image != "" || r.Approval != "absent" || r.Choices["demo"] != a || !absent(filepath.Join(f.root, "calls")) {
		t.Fatalf("unknown approval: %s", raw)
	}
}
