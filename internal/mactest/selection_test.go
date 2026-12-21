package mactest

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
)

func encode(v any) string { b, _ := json.Marshal(v); return string(b) }
func sessionFixture(t *testing.T) *pullTest {
	t.Helper()
	f := pullFixture(t)
	for _, name := range vmNames {
		b, err := os.ReadFile(filepath.Join(f.root, "payload", name))
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(f.dest, name), string(b))
	}
	b, _ := os.ReadFile(filepath.Join(f.root, "payload/manifest.json"))
	write(t, filepath.Join(f.root, filepath.Base(f.dest)+".json"), string(b))
	write(t, f.policyFile, encode(policyFile{policy: policy{HostID: f.id, SessionImage: f.image, AllowStandardNetwork: true}, Sessions: new(true)}))
	if err := os.Mkdir(filepath.Join(f.home, "atelier-mac-test/evidence"), 0700); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestSelectLiveMac(t *testing.T) {
	f := sessionFixture(t)
	// Only the relay is simulated. Exercise the actual local RPC and preflight.
	rpc.Register(f.reg, rpc.Spec{Name: "host.list", Safety: rpc.ReadOnly, Summary: "Fixture inventory."}, func(context.Context, struct{}) (fleet.Inventory, error) {
		var inv fleet.Inventory
		for _, name := range []string{"down", "replaced", "busy", "legacy", "idle", "inconsistent", "missing", "invalid", "unsigned", "unchecked", "rebound", "different", "approved"} {
			m := fleet.ListEntry{Host: name, NodeID: "n" + name, HostID: "id" + name, Status: fleet.Online}
			if name == "down" {
				m.Status = fleet.Offline
			}
			revision := rpc.APIRevision
			if name == "legacy" {
				revision = 11
			}
			inv.Hosts = append(inv.Hosts, fleet.Snapshot{ListEntry: m, APIRevision: revision})
		}
		return inv, nil
	})
	rpc.Register(f.reg, rpc.Spec{Name: "host.call", Safety: rpc.Mutating, Summary: "Fixture relay."}, func(_ context.Context, p fleet.CallParams) (readiness, error) {
		if len(p.Hosts) != 1 || p.Method != "mac_test.ready" {
			t.Error("unexpected dispatch")
			return readiness{}, nil
		}
		n := p.Hosts[0]
		r := readiness{Revision: rpc.APIRevision, HostID: "id" + n, Permissions: clean, Slots: 1, Image: f.image}
		r.Choices = map[string]approval{"clean": {Image: f.image}}
		switch n {
		case "inconsistent":
			r.Choices["clean"] = approval{Image: imagePrefix + strings.Repeat("a", 64)}
		case "missing", "invalid", "unsigned", "unchecked", "rebound", "different", "approved":
			pins := approval{f.image, "12345ABCDE", "org.example.Test", []string{"microphone"}}
			r.Permissions, r.Approval = preapproved, "demo"
			r.TeamID, r.BundleID = pins.TeamID, pins.BundleID
			switch n {
			case "missing":
				r.BundleID = ""
			case "invalid":
				r.TeamID, pins.TeamID = "bad", "bad"
			case "unchecked":
				pins.Checks = nil
			case "rebound":
				pins.TeamID = "ABCDEFGHIJ"
			case "different":
				pins.Image = imagePrefix + strings.Repeat("a", 64)
			}
			if n != "unsigned" {
				r.Choices = map[string]approval{"demo": pins}
			}
		case "down", "legacy":
			t.Errorf("contacted ineligible peer %s", n)
		case "replaced":
			r.HostID = "other"
		case "busy":
			r.Busy = true
			r.Slots = 0
			r.Reason = slotBusy
		}
		return r, nil
	})
	check := func(name, want string) {
		t.Helper()
		raw, err := testclient.Call(t, f.c, "mac_test.select", encode(target{Host: name}))
		var got selection
		if err != nil || json.Unmarshal(raw, &got) != nil || len(got.Checked) == 0 || want == "" && got.Selected != nil || want != "" && (got.Selected == nil || got.Selected.Host != want) {
			t.Fatalf("%s: %s %v", name, raw, err)
		}
		if name == "idle" && (got.Selected.AllowStandardNetwork || !strings.Contains(string(raw), `"allow_standard_network":false`)) {
			t.Fatalf("lost offline-only peer policy: %s", raw)
		}
		if name == "legacy" && !strings.Contains(got.Checked[0].Reason, "incompatible API revision") {
			t.Fatalf("missing upgrade guidance: %s", raw)
		}
	}
	for _, host := range []string{"missing", "invalid", "unsigned", "unchecked", "rebound", "different", "approved"} {
		raw, err := testclient.Call(t, f.c, "mac_test.select", encode(target{Host: host, modeParams: modeParams{Permissions: preapproved, Approval: new("demo")}}))
		var got selection
		if err != nil || json.Unmarshal(raw, &got) != nil || (got.Selected != nil) != (host == "approved") {
			t.Fatalf("approval pins %s: %s %v", host, raw, err)
		}
	}
	check("", "@self")
	check("idle", "idle")
	for host, state := range map[string]string{"idle": "ready", "down": "offline", "legacy": "incompatible", "busy": "busy", "replaced": "offline"} {
		raw, e := testclient.Call(t, f.c, "mac_test.preflight", encode(projectTarget{Host: host, Requirements: Requirements{Image: "clean"}}))
		var got selection
		if e != nil || json.Unmarshal(raw, &got) != nil || len(got.Checked) != 1 || got.Checked[0].State != state || (got.Selected != nil) != (state == "ready") {
			t.Fatalf("peer %s: %s %v", host, raw, e)
		}
	}
	for _, name := range []string{"busy", "down", "replaced", "legacy", "inconsistent", "unknown"} {
		check(name, "")
	}
	write(t, f.policyFile, encode(policy{HostID: f.id, Base: "golden", Image: f.image}))
	check("@self", "")
	check("", "idle")
	if !absent(f.workspace) || !absent(filepath.Join(f.root, "calls")) {
		t.Fatal("selection mutated state")
	}
}

func TestSessionStorage(t *testing.T) {
	for _, name := range []string{".tart", ".tart/vms"} {
		for _, mode := range []string{"symlink", "writable"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				f := sessionFixture(t)
				path := filepath.Join(f.home, name)
				if mode == "symlink" {
					if os.Rename(path, path+"-real") != nil || os.Symlink(path+"-real", path) != nil {
						t.Fatal("fixture")
					}
				} else if err := os.Chmod(path, 0770); err != nil {
					t.Fatal(err)
				}
				raw, e := testclient.Call(t, f.c, "mac_test.ready", "{}")
				var st readiness
				if e != nil || json.Unmarshal(raw, &st) != nil || st.Slots != 0 || !strings.Contains(st.Reason, "owner-controlled") {
					t.Fatalf("unsafe storage: %s %v", raw, e)
				}
			})
		}
	}
}

func TestSessionManifestPermissions(t *testing.T) {
	f := sessionFixture(t)
	path := filepath.Join(f.root, filepath.Base(f.dest)+".json")
	for _, mode := range []os.FileMode{0644, 0660, 0600} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		raw, err := testclient.Call(t, f.c, "mac_test.ready", "{}")
		var st readiness
		if err != nil || json.Unmarshal(raw, &st) != nil || (st.Slots == 1) != (mode == 0600) {
			t.Errorf("mode %04o: %s %v", mode, raw, err)
		}
	}
}

func TestSessionExchangePermissions(t *testing.T) {
	for _, name := range []string{".", "apps", "evidence"} {
		t.Run(name, func(t *testing.T) {
			f := sessionFixture(t)
			path := filepath.Join(f.home, "atelier-mac-test", name)
			for _, mode := range []os.FileMode{0500, 0600, 0750, 0700} {
				if err := os.Chmod(path, mode); err != nil {
					t.Fatal(err)
				}
				raw, err := testclient.Call(t, f.c, "mac_test.ready", "{}")
				var st readiness
				if err != nil || json.Unmarshal(raw, &st) != nil {
					t.Fatalf("mac_test.ready: %s %v", raw, err)
				}
				if mode == 0700 {
					if st.Slots != 1 {
						t.Errorf("restored mode 0700: %s", raw)
					}
				} else if st.Slots != 0 || !strings.Contains(st.Reason, "0700") {
					t.Errorf("mode %04o: %s", mode, raw)
				}
			}
		})
	}
}

func TestSessionPolicy(t *testing.T) {
	f := sessionFixture(t)
	base := filepath.Base(f.dest)
	for _, tc := range []struct {
		fields              string
		canValidate, canRun bool
	}{
		{`"sessions":true,"session_image":"` + f.image + `"`, true, true},
		{`"sessions":true,"session_image":"` + f.image + `","allow_standard_network":"true"`, false, false},
		{`"sessions":true,"session_image":"` + f.image + `","allow_standard_network":false,"allow_standard_network":true`, false, false},
		{`"base":"` + base + `","session_image":"` + f.image + `"`, true, true},
		{`"base":"` + base + `"`, true, false},
		{`"base":"golden","sessions":false`, false, false},
		{`"base":"golden","allow_standard_network":true`, false, false},
		{`"base":"` + base + `","sessions":true,"session_image":"` + f.image + `"`, false, false},
		{`"image":"` + f.image + `"`, false, false},
		{`"session_image":"` + f.image + `"`, false, false},
		{`"session_image":"` + f.image + `","image":"` + f.image + `"`, false, false},
		{`"base":"golden","session_image":"` + f.image + `"`, false, false},
		{`"base":"golden","sessions":true,"session_image":"` + f.image + `"`, false, false},
		{`"base":"` + base + `","sessions":false,"session_image":"` + f.image + `"`, false, false},
		{`"sessions":true,"image":"` + f.image + `"`, false, false},
		{`"sessions":true,"session_image":"` + f.image + `","image":"latest"`, false, false},
		{`"sessions":true,"session_image":"` + f.image + `","sessions":true`, false, false},
		{`"sessions":true,"session_image":"` + f.image + `","peer_node_id":"../invalid"`, false, false},
		{`"sessions":true,"session_image":"ghcr.io/` + repository + `:latest"`, false, false},
	} {
		write(t, f.policyFile, `{"host_id":"`+f.id+`",`+tc.fields+`}`)
		raw, err := testclient.Call(t, f.c, "mac_test.status", "{}")
		var st status
		if err != nil || json.Unmarshal(raw, &st) != nil || st.Ready != tc.canValidate {
			t.Errorf("mac_test.status for %s: %s %v", tc.fields, raw, err)
		}
		raw, err = testclient.Call(t, f.c, "mac_test.ready", "{}")
		var got readiness
		if err != nil || json.Unmarshal(raw, &got) != nil || (got.Slots == 1) != tc.canRun || (got.Image == f.image) != tc.canRun {
			t.Errorf("mac_test.ready for %s: %s %v", tc.fields, raw, err)
		}
	}
}

func TestSessionRefreshAndRollback(t *testing.T) {
	f := sessionFixture(t)
	// A distinct, valid manifest over the same tiny VM contents.
	raw, err := os.ReadFile(filepath.Join(f.root, "payload/manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	updated := append(raw, '\n')
	write(t, filepath.Join(f.root, "payload/manifest.json"), string(updated))
	old := f.image
	f.image = fmt.Sprintf("%s%x", imagePrefix, sha256.Sum256(updated))
	f.transport = registryFixture{f.image, challenge, 401}
	write(t, filepath.Join(f.root, "image"), f.image)
	p := policyFile{policy: policy{HostID: f.id, SessionImage: old, Image: f.image}, Sessions: new(true)}
	write(t, f.policyFile, encode(p))
	check := func(want string) {
		t.Helper()
		raw, e := testclient.Call(t, f.c, "mac_test.select", encode(target{Host: "@self"}))
		var got selection
		if e != nil || json.Unmarshal(raw, &got) != nil || got.Selected == nil || got.Selected.Image != want {
			t.Fatalf("select %s: %s %v", want, raw, e)
		}
	}
	check(old)
	snap, r := f.wait(t, testclient.StartJob(t, f.c, pull, f.request))
	if snap.State != job.Succeeded || !r.Clean || r.InstalledBase != destination(f.image) {
		t.Fatal(string(snap.Result))
	}
	check(old)
	p.Image = ""
	p.SessionImage = f.image
	write(t, f.policyFile, encode(p))
	check(f.image)
	p.SessionImage = old
	write(t, f.policyFile, encode(p))
	// Both VMs have identical contents. Only the prior base can satisfy
	// selection and validation once the refreshed VM is out of the way.
	if err := os.Rename(filepath.Join(f.root, "vms", r.InstalledBase), filepath.Join(f.root, "unavailable")); err != nil {
		t.Fatal(err)
	}
	check(old)
	if err := os.RemoveAll(filepath.Join(f.root, "fake")); err != nil {
		t.Fatal(err)
	}
	snap = testclient.Wait(t, f.c, testclient.StartJob(t, f.c, validate, f.request))
	if snap.State != job.Succeeded {
		t.Fatal(string(snap.Result))
	}
}

func TestReadySelectedBaseChanges(t *testing.T) {
	f := sessionFixture(t)
	// The selected image disappears while Tart is being verified.
	f.verify = func(context.Context, string) bool {
		if err := os.Rename(f.dest, f.dest+".moved"); err != nil {
			t.Error(err)
		}
		return true
	}
	raw, err := testclient.Call(t, f.c, "mac_test.ready", "{}")
	var r readiness
	if err != nil || json.Unmarshal(raw, &r) != nil || r.Slots != 0 || r.Choices["clean"].Image != "" {
		t.Fatalf("unavailable image still selectable: %s %v", raw, err)
	}
}

func TestReadyHostFailureHidesAllChoices(t *testing.T) {
	f, clean := appFixture(t)
	approved := approveApp(t, f, clean)
	f.verify = func(context.Context, string) bool { return false }
	for _, mode := range []modeParams{clean.modeParams, approved.modeParams, {Permissions: preapproved, Approval: new("absent")}} {
		raw, err := testclient.Call(t, f.c, "mac_test.ready", encode(mode))
		var r readiness
		if err != nil || json.Unmarshal(raw, &r) != nil || r.Slots != 0 || len(r.Choices) != 0 || r.AllowStandardNetwork || !strings.Contains(r.Reason, "Tart") {
			t.Fatalf("partial choices after host failure: %s %v", raw, err)
		}
	}
}

func TestReadyNetworkRevoked(t *testing.T) {
	f := sessionFixture(t)
	revoked := policyFile{policy: policy{HostID: f.id, SessionImage: f.image}, Sessions: new(true)}
	f.capacity = func(string) bool {
		return os.WriteFile(f.policyFile, []byte(encode(revoked)), 0600) == nil
	}
	raw, err := testclient.Call(t, f.c, "mac_test.ready", "{}")
	var r readiness
	if err != nil || json.Unmarshal(raw, &r) != nil || r.Slots != 0 || len(r.Choices) != 0 || r.AllowStandardNetwork || !strings.Contains(r.Reason, "policy changed") {
		t.Fatalf("stale network approval: %s %v", raw, err)
	}
}

func TestProjectPreflight(t *testing.T) {
	f, p := appFixture(t)
	p = approveApp(t, f, p)
	original, err := os.ReadFile(f.policyFile)
	if err != nil {
		t.Fatal(err)
	}
	q := projectTarget{Host: "@self", Requirements: Requirements{Image: "clean"}}
	check := func(state string) {
		t.Helper()
		raw, e := testclient.Call(t, f.c, "mac_test.preflight", encode(q))
		var got selection
		if e != nil || json.Unmarshal(raw, &got) != nil || len(got.Checked) != 1 || got.Checked[0].State != state || got.Checked[0].Next == "" || (got.Selected != nil) != (state == "ready") || got.Selected != nil && got.Selected.IdentityMatched != (q.TeamID != "") {
			t.Fatalf("%s: %s %v", state, raw, e)
		}
	}
	check("ready")
	q.Requirements = Requirements{"new-app", []string{"accessibility"}}
	check("prepare")
	q.Image = "demo"
	check("ready")
	q.TeamID, q.BundleID = p.Artifact.TeamID, p.Artifact.BundleID
	check("ready")
	q.TeamID = "AAAAAAAAA1"
	check("refresh")
	q.TeamID = p.Artifact.TeamID
	q.Permissions = []string{"screen-recording"}
	check("refresh")
	f.admission.Lock()
	f.active = true
	f.admission.Unlock()
	check("busy")
	f.admission.Lock()
	f.active = false
	f.admission.Unlock()
	if data, err := os.ReadFile(f.policyFile); err != nil || string(data) != string(original) || !absent(f.workspace) || !absent(filepath.Join(f.root, "calls")) {
		t.Fatal("preflight changed policy or launched Tart")
	}
}

func TestProjectRuleReadiness(t *testing.T) {
	f, q := approvalFixture(t)
	rule := projectRule{q.AppName, q.TeamID, q.BundleID, q.Permissions, strings.Repeat("a", 64)}
	cfg := policyFile{policy: policy{HostID: f.id, SessionImage: f.image, Console: &consolePolicy{
		Nodes: []string{"nOwner"}, SHA256: strings.Repeat("1", 64), Projects: map[string]projectRule{q.Image: rule},
	}}, Sessions: new(true)}
	save := func() { write(t, f.policyFile, encode(cfg)) }
	save()
	db := records{HostID: f.id, Active: map[string]activation{q.Image: {rule, localPrefix + strings.Repeat("1", 64)}}}
	path := filepath.Join(f.home, ".config/atelier", recordFile)
	write(t, path, encode(db))
	check := func(req Requirements, state, reason string) {
		t.Helper()
		raw, e := testclient.Call(t, f.c, "mac_test.preflight", encode(projectTarget{Requirements: req, Host: "@self"}))
		var got selection
		if e != nil || json.Unmarshal(raw, &got) != nil || len(got.Checked) != 1 || got.Checked[0].State != state || !strings.Contains(got.Checked[0].Reason, reason) || (got.Selected != nil) != (state == "ready") {
			t.Fatalf("want %s %s, got %s %v", state, reason, raw, e)
		}
	}
	for reason, alter := range map[string]func(*projectRule){
		"installer":         func(p *projectRule) { p.Installer = strings.Repeat("b", 64) },
		"signing":           func(p *projectRule) { p.TeamID = "ABCDEFGHIJ" },
		"permission checks": func(p *projectRule) { p.Checks = []string{"other"} },
	} {
		changed := rule
		alter(&changed)
		cfg.Console.Projects[q.Image] = changed
		save()
		check(q.Requirements, "refresh", reason)
	}
	cfg.Console.Projects[q.Image] = rule
	save()
	write(t, path, "{")
	cleanReq := Requirements{Image: "clean"}
	check(cleanReq, "ready", "")
	runClean := runParams{HostID: f.id, Image: f.image, Network: offline, Artifact: *q.Artifact}
	id := testclient.StartJob(t, f.c, run, encode(runClean))
	f.stopReady(t, id)
	if snap, r := f.waitSession(t, id); snap.State != job.Succeeded || !r.Clean {
		t.Fatal("damaged request records blocked clean session")
	}
	check(q.Requirements, "incompatible", recordFile)
	if _, e := testclient.Call(t, f.c, "mac_test.prepare", encode(q)); e == nil {
		t.Fatal("accepted damaged request storage")
	}
	if _, e := testclient.Call(t, f.c, "mac_test.inventory", "{}"); e == nil {
		t.Fatal("listed damaged request storage")
	}
	for _, alter := range []func(*projectRule){
		func(p *projectRule) { p.TeamID = "short" }, func(p *projectRule) { p.BundleID = "invalid" },
		func(p *projectRule) { p.Checks = []string{"a", "a"} }, func(p *projectRule) { p.AppName = "../X.app" },
		func(p *projectRule) { p.Installer = "wrong" },
	} {
		invalid := rule
		alter(&invalid)
		cfg.Console.Projects[q.Image] = invalid
		save()
		check(cleanReq, "incompatible", "")
	}
	cfg.Console.Projects = map[string]projectRule{"clean": rule}
	save()
	check(cleanReq, "incompatible", "")
	cfg.Console.Projects = map[string]projectRule{q.Image: rule}
	cfg.Retire = f.image
	save()
	check(cleanReq, "incompatible", "")
	cfg.Retire = ""
	cfg.Approvals = map[string]approval{q.Image: {localPrefix + strings.Repeat("b", 64), rule.TeamID, rule.BundleID, rule.Checks}}
	save()
	check(cleanReq, "incompatible", "")
	cfg.Approvals = nil
	cfg.Sessions = nil
	cfg.Base = destination(f.image)
	save()
	check(cleanReq, "incompatible", "")
}

func TestMissingNamedVM(t *testing.T) {
	f, p := appFixture(t)
	p = approveApp(t, f, p)
	path := filepath.Join(f.root, "vms", destination(p.Image))
	moved := path + "-moved"
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"refresh", "incompatible"} {
		raw, e := testclient.Call(t, f.c, "mac_test.preflight", `{"image":"demo","permissions":["accessibility"],"host":"@self"}`)
		var got selection
		if e != nil || json.Unmarshal(raw, &got) != nil || len(got.Checked) != 1 || got.Checked[0].State != state || got.Selected != nil {
			t.Fatalf("want %s got %s %v", state, raw, e)
		}
		if state == "refresh" && os.Mkdir(path, 0700) != nil {
			t.Fatal("create incomplete VM")
		}
	}
}
