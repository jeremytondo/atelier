package mactest

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
)

// Keep the clean digest installed throughout. A different manifest and disk
// ensure a preapproved session cannot pass by silently cloning clean.
func approveApp(t *testing.T, f *pullTest, p runParams) runParams {
	t.Helper()
	return installApproval(t, f, p, "demo", "test", "accessibility")
}

func installApproval(t *testing.T, f *pullTest, p runParams, name, block string, checks ...string) runParams {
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
	cfg.Approvals[name] = approval{p.Image, p.Artifact.TeamID, p.Artifact.BundleID, checks}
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
	second.Network = standard
	second.Artifact = demo("different app")
	second.Artifact.TeamID = "BBBBB23456"
	second.Artifact.BundleID = "org.example.Other"
	second.Artifact.AppName = "Other.app"
	second.Artifact.Build = "512"
	otherChecks := []string{"screen-recording", "microphone"}
	second = installApproval(t, f, second, "other", "more", otherChecks...)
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
		if e != nil || json.Unmarshal(raw, &got) != nil || got.Selected == nil || got.Selected.Image != p.Image || got.Selected.Permissions != p.mode() || got.Selected.Approval != p.name() || got.Selected.Choices["clean"].Image != first.Image || got.Selected.Choices["demo"].Image != approved.Image || !reflect.DeepEqual(got.Selected.Choices["other"], approval{second.Image, second.Artifact.TeamID, second.Artifact.BundleID, otherChecks}) {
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
		want := map[string][]string{"demo": {"accessibility"}, "other": otherChecks}[p.name()]
		key := p.name()
		if key == "" {
			key = "clean"
		}
		if !slices.Equal(got.Selected.Choices[key].Checks, want) || !slices.Equal(initial.AppChecks, want) {
			t.Fatalf("wrong checks on selection or start: %s %s", encode(got), encode(initial))
		}
		ref := sessionRef{f.id, snap.JobID}
		r := waitReady(t, f.c, ref, 1)
		if r.Network != network || r.Permissions != p.mode() || r.Approval != p.name() || r.Image != p.Image || r.VerifiedArtifact == nil || *r.VerifiedArtifact != p.Artifact || !slices.Contains(r.Passed, "running_build") || !slices.Equal(r.AppChecks, want) {
			t.Fatal(encode(r))
		}
		var passed []string
		for _, check := range r.Passed {
			if name, ok := strings.CutPrefix(check, "app_"); ok {
				passed = append(passed, name)
			}
		}
		if !slices.Equal(passed, want) {
			t.Fatalf("wrong probes %v, want %v", passed, want)
		}
		action(t, f.c, "stop", actionParams{ref, 1})
		done, r := f.waitSession(t, snap.JobID)
		if done.State != job.Succeeded || !r.Clean || !absent(f.workspace) {
			t.Fatal(string(done.Result))
		}
	}
	log, _ := os.ReadFile(filepath.Join(f.root, "calls"))
	if strings.Count(string(log), "run --no-audio --no-clipboard --no-graphics probe\n") != 3 || strings.Count(string(log), "run --net-fd=3 --no-audio --no-clipboard --no-graphics probe\n") != 1 || strings.Count(string(log), "/usr/local/libexec/atelier-test-accessibility") != 2 || strings.Count(string(log), "/usr/local/libexec/atelier-test-") != 4 {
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
	write(t, f.policyFile, encode(policyFile{policy: policy{SessionImage: f.image, HostID: f.id, Approvals: map[string]approval{"demo": {f.image, a.Artifact.TeamID, a.Artifact.BundleID, []string{"accessibility"}}}}, Sessions: new(true)}))
	reject(p)
}

func (f *pullTest) noScreenshots(t *testing.T, snap job.Snapshot, r result) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(f.home, "atelier-mac-test/evidence", snap.JobID, "*.png"))
	if err != nil || len(files) != 0 || len(r.Session.Screenshots) != 0 {
		t.Fatal("failed permission check retained a screenshot")
	}
}

func TestCanceledAppCheck(t *testing.T) {
	f, p := appFixture(t)
	p = approveApp(t, f, p)
	f.image = p.Image
	write(t, filepath.Join(f.root, "payload/disk.img"), "testpart")
	pause := filepath.Join(f.root, "pause-grant")
	write(t, pause, "")
	id := testclient.StartJob(t, f.c, run, encode(p))
	testutil.WaitFor(t, 10*time.Second, func() bool { return !absent(filepath.Join(f.root, "paused")) })
	if _, err := testclient.Call(t, f.c, "job.cancel", encode(job.CancelParams{JobID: id})); err != nil {
		t.Fatal(err)
	}
	snap, r := f.waitSession(t, id)
	f.noScreenshots(t, snap, r)
	if snap.State != job.Canceled || r.DeniedCheck != "" || !r.Clean || r.Failed != "app_accessibility" {
		t.Fatal(string(snap.Result))
	}
	if os.Remove(pause) != nil || os.RemoveAll(filepath.Join(f.root, "fake")) != nil {
		t.Fatal("reset fake guest")
	}
	prepareFakeApp(t, f)
	id = testclient.StartJob(t, f.c, run, encode(p))
	f.stopReady(t, id)
	snap, r = f.waitSession(t, id)
	if snap.State != job.Succeeded || !r.Clean || !slices.Contains(r.Passed, "app_accessibility") {
		t.Fatal("cancellation poisoned the approved image")
	}
}

func TestMissingAppGrant(t *testing.T) {
	for _, flag := range []string{"denied-grant", "denied-replaced", "no-grant", "wrong-grant", "grant-prompt"} {
		t.Run(flag, func(t *testing.T) {
			f, p := appFixture(t)
			p = approveApp(t, f, p)
			f.image = p.Image
			write(t, filepath.Join(f.root, "payload/disk.img"), "testpart")
			write(t, filepath.Join(f.root, flag), "")
			snap, r := f.waitSession(t, testclient.StartJob(t, f.c, run, encode(p)))
			if snap.State != job.Failed || r.Failed != "app_accessibility" || !r.Clean || r.Session.Ready || !absent(f.workspace) || !slices.Contains(r.Passed, "peekaboo_permissions") || snap.Error == nil || !strings.Contains(snap.Error.Message, "accessibility") || !strings.Contains(snap.Error.Message, "offline") || strings.Contains(encode(snap), "sensitive-") {
				t.Fatalf("%s %v", snap.Result, snap.Error)
			}
			raw, e := testclient.Call(t, f.c, "mac_test.preflight", encode(projectTarget{Host: "@self", Requirements: Requirements{"demo", []string{"accessibility"}}, ArtifactSHA256: p.Artifact.SHA256}))
			var got selection
			f.noScreenshots(t, snap, r)
			if flag != "denied-grant" {
				if e != nil || json.Unmarshal(raw, &got) != nil || got.Selected == nil || got.Selected.Image != p.Image || r.DeniedCheck != "" {
					t.Fatalf("ambiguous failure invalidated image: %s %v", raw, e)
				}
				return
			}
			if r.DeniedCheck != "accessibility" || e != nil || json.Unmarshal(raw, &got) != nil || got.Selected != nil || len(got.Checked) != 1 || got.Checked[0].State != "refresh" || !strings.Contains(got.Checked[0].Reason, "app_accessibility") {
				t.Fatalf("lost build denial: %s %v", raw, e)
			}
			if inv := f.inventory(t); inv.Denials[p.Image][p.Artifact.SHA256] != "app_accessibility" {
				t.Fatal("denial not visible in inventory")
			}
			if _, e := testclient.Call(t, f.c, run, encode(p)); e == nil || !absent(f.workspace) {
				t.Fatal("direct start bypassed failed live action")
			}
		})
	}
}

func TestSecondAppCheckFailure(t *testing.T) {
	for _, flag := range []string{"missing-mic", "wrong-mic"} {
		t.Run(flag, func(t *testing.T) {
			f, p := appFixture(t)
			p = installApproval(t, f, p, "recorder", "test", "screen-recording", "microphone", "accessibility")
			f.image = p.Image
			write(t, filepath.Join(f.root, "payload/disk.img"), "testpart")
			write(t, filepath.Join(f.root, flag), "")
			if _, e := testclient.Call(t, f.c, run, `{"checks":["screen-recording"],`+encode(p)[1:]); e == nil || e.Data.Code != rpc.CodeBadRequest {
				t.Fatal("caller changed checks", e)
			}
			snap, r := f.waitSession(t, testclient.StartJob(t, f.c, run, encode(p)))
			log, _ := os.ReadFile(filepath.Join(f.root, "calls"))
			f.noScreenshots(t, snap, r)
			if snap.State != job.Failed || !r.Clean || r.Session.Ready || !absent(f.workspace) || !slices.Contains(r.Passed, "app_screen-recording") || r.Failed != "app_microphone" || strings.Contains(string(log), "atelier-test-accessibility") || snap.Error == nil || !strings.Contains(snap.Error.Message, "microphone") || !strings.Contains(snap.Error.Message, "offline") {
				t.Fatalf("%s %v", snap.Result, snap.Error)
			}
		})
	}
}

func TestGuestModeDiscovery(t *testing.T) {
	f := sessionFixture(t)
	raw, e := testclient.Call(t, f.c, "help.method", `{"method":"mac_test.start"}`)
	var doc rpc.MethodDoc
	if e != nil || json.Unmarshal(raw, &doc) != nil || !doc.Available || !strings.Contains(doc.Description, "allow_standard_network") || !strings.Contains(string(raw), "Tailscale") || !strings.Contains(string(raw), "owner access") || !strings.Contains(string(raw), `"enum":["standard","offline"]`) || !strings.Contains(string(raw), `"enum":["clean","preapproved"]`) {
		t.Fatalf("discovery %s %v", raw, e)
	}
}

func TestInvalidNamedApprovals(t *testing.T) {
	f, p := appFixture(t)
	approved := approveApp(t, f, p)
	a := approval{approved.Image, p.Artifact.TeamID, p.Artifact.BundleID, []string{"accessibility"}}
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
	for _, bad := range []approval{{f.image, a.TeamID, a.BundleID, a.Checks}, {a.Image, "", a.BundleID, a.Checks}, {a.Image, a.TeamID, "", a.Checks}, {a.Image, a.TeamID, "not-dotted", a.Checks}} {
		cfg.Approvals = map[string]approval{"demo": bad}
		invalid(encode(cfg))
	}
	for _, checks := range [][]string{nil, {""}, {"../bad"}, {"a b"}, {"Camera"}, {strings.Repeat("a", 33)}, {"camera", "camera"}, {"a", "b", "c", "d", "e", "f", "g", "h", "i"}} {
		bad := a
		bad.Checks = checks
		cfg.Approvals = map[string]approval{"demo": bad}
		invalid(encode(cfg))
	}
	cfg.Approvals = map[string]approval{"demo": a}
	invalid(strings.Replace(encode(cfg), `["accessibility"]`, `[]`, 1))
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
	if err != nil || json.Unmarshal(raw, &r) != nil || r.Slots != 0 || r.Image != "" || r.Approval != "absent" || !reflect.DeepEqual(r.Choices["demo"], a) || !absent(filepath.Join(f.root, "calls")) {
		t.Fatalf("unknown approval: %s", raw)
	}
}

func TestStandardNetworkOptIn(t *testing.T) {
	f, cleanApp := appFixture(t)
	approved := approveApp(t, f, cleanApp)
	cfg, ok := f.policy()
	if !ok {
		t.Fatal("missing fixture policy")
	}
	cfg.AllowStandardNetwork = false
	legacy := encode(cfg)
	cfg.Base = ""
	current := encode(policyFile{policy: cfg, Sessions: new(true)})
	flag := func(allowed bool) string {
		return fmt.Sprintf(`{"allow_standard_network":%t,%s`, allowed, current[1:])
	}
	for _, tc := range []struct {
		name, policy string
		allowed      bool
	}{
		{"legacy", legacy, false},
		{"absent", current, false},
		{"opt-in", flag(true), true},
		{"revoked", flag(false), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(t, f.policyFile, tc.policy)
			for _, p := range []runParams{cleanApp, approved} {
				raw, e := testclient.Call(t, f.c, "mac_test.ready", encode(p.modeParams))
				var ready readiness
				if e != nil || json.Unmarshal(raw, &ready) != nil || ready.Slots != 1 || ready.Image != p.Image || ready.AllowStandardNetwork != tc.allowed || !strings.Contains(string(raw), `"allow_standard_network":`) {
					t.Fatalf("ready: %s %v", raw, e)
				}
				raw, e = testclient.Call(t, f.c, "mac_test.select", encode(target{Host: "@self", modeParams: p.modeParams}))
				var s selection
				if e != nil || json.Unmarshal(raw, &s) != nil || s.Selected == nil || s.Selected.Image != p.Image || s.Selected.AllowStandardNetwork != tc.allowed {
					t.Fatalf("select: %s %v", raw, e)
				}
				if tc.allowed {
					continue
				}
				for _, network := range []networkMode{"", standard} {
					p.Network = network
					_, e := testclient.Call(t, f.c, run, encode(p))
					if e == nil || e.Data.Code != rpc.CodeRefused || !strings.Contains(e.Message, `"network":"offline"`) || !strings.Contains(e.Message, `"allow_standard_network":true`) || !strings.Contains(e.Message, "mac-test.json") {
						t.Fatalf("start %s %q: %v", p.mode(), network, e)
					}
				}
			}
		})
	}
	const override = `{"allow_standard_network":true}`
	for method, params := range map[string]string{
		"mac_test.ready": override, "mac_test.select": override,
		run: `{"allow_standard_network":true,` + encode(cleanApp)[1:],
	} {
		if _, e := testclient.Call(t, f.c, method, params); e == nil || e.Data.Code != rpc.CodeBadRequest {
			t.Fatalf("owner-only setting accepted by %s: %v", method, e)
		}
	}

	// Revoke only this flag between the admission snapshot and the second
	// policy read. A stale grant must never make it into a job.
	write(t, f.policyFile, flag(true))
	f.capacity = func(string) bool {
		return os.WriteFile(f.policyFile, []byte(flag(false)), 0600) == nil
	}
	if _, e := testclient.Call(t, f.c, run, encode(cleanApp)); e == nil || !strings.Contains(e.Message, "policy changed") {
		t.Fatalf("stale network permission: %v", e)
	}
	raw, e := testclient.Call(t, f.c, "job.list", "{}")
	var list job.List
	evidence, err := os.ReadDir(filepath.Join(f.home, "atelier-mac-test/evidence"))
	if e != nil || json.Unmarshal(raw, &list) != nil || len(list.Jobs) != 0 || err != nil || len(evidence) != 0 || !absent(f.workspace) || !absent(filepath.Join(f.root, "calls")) {
		t.Fatalf("refusal left side effects: %s %v %v", raw, e, err)
	}
}

func TestOfflineWithoutNetworkOptIn(t *testing.T) {
	for _, name := range []string{"legacy-clean", "named"} {
		t.Run(name, func(t *testing.T) {
			f, p := appFixture(t)
			write(t, f.policyFile, encode(policy{HostID: f.id, Base: destination(f.image), SessionImage: f.image}))
			if name == "named" {
				p = approveApp(t, f, p)
				f.image = p.Image
				write(t, filepath.Join(f.root, "payload/disk.img"), "testpart")
			}
			p.Network = offline
			id := testclient.StartJob(t, f.c, run, encode(p))
			f.stopReady(t, id)
			snap, r := f.waitSession(t, id)
			log, err := os.ReadFile(filepath.Join(f.root, "calls"))
			if err != nil || snap.State != job.Succeeded || !r.Clean || r.Network != offline || r.Approval != p.name() || !strings.Contains(string(log), "run --net-fd=3 ") {
				t.Fatalf("offline launch: %s %v", snap.Result, err)
			}
		})
	}
}
