package mactest

import (
	"context"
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

func approvalFixture(t *testing.T) (*pullTest, prepareParams) {
	f, p := appFixture(t)
	return f, prepareParams{Requirements: Requirements{"demo", []string{"accessibility"}}, HostID: f.id, AppName: p.Artifact.AppName, TeamID: p.Artifact.TeamID, BundleID: p.Artifact.BundleID, Artifact: &p.Artifact}
}

func (f *pullTest) prepareForTest(t *testing.T, q prepareParams, state string, expected ...string) pending {
	t.Helper()
	call := prepareCall{prepareParams: q}
	if len(expected) > 0 {
		call.Expected = &expected[0]
	}
	raw, e := testclient.Call(t, f.c, "mac_test.prepare", encode(call))
	var p pending
	if e != nil || json.Unmarshal(raw, &p) != nil || p.State != state || p.ID == "" || p.Clean != f.image {
		t.Fatalf("prepare %s %v", raw, e)
	}
	return p
}
func (f *pullTest) inventory(t *testing.T) inventory {
	t.Helper()
	raw, e := testclient.Call(t, f.c, "mac_test.inventory", "{}")
	var i inventory
	if e != nil || json.Unmarshal(raw, &i) != nil || i.HostID != f.id {
		t.Fatalf("inventory %s %v", raw, e)
	}
	return i
}
func TestPriorApprovalChange(t *testing.T) {
	f, q := approvalFixture(t)
	waiting := q
	waiting.Artifact = nil
	pending := f.prepareForTest(t, waiting, "needs_build")
	p := approveApp(t, f, runParams{Artifact: *q.Artifact})
	if p.Image == pending.Previous || f.inventory(t).Images["demo"].Image != p.Image {
		t.Fatal("previous didn't change")
	}
	if _, e := testclient.Call(t, f.c, "mac_test.prepare", encode(prepareCall{q, &pending.ID})); e == nil || e.Data.Code != rpc.CodeRefused || !strings.Contains(e.Message, "previous approval changed") || strings.Contains(e.Message, pending.ID) {
		t.Fatal("obsolete continuation accepted")
	}
	inv := f.inventory(t)
	if len(inv.Pending) != 1 || inv.Pending[0].Artifact != nil || !absent(filepath.Join(f.root, requestDir, pending.ID+".zip")) {
		t.Fatal("modified existing request")
	}
	if inv.Pending[0].State != "approval_changed" || !strings.Contains(inv.Pending[0].Next, "owner") {
		t.Fatal("inventory still recommends attaching after approved image changed")
	}
	ref := encode(requestRef{f.id, pending.ID})
	if _, e := testclient.Call(t, f.c, "mac_test.cancel_preparation", ref); e != nil {
		t.Fatal(e)
	}

	// A signed refresh bound to the old approval must also refuse both
	// local attendance and private console access after the owner removes it.
	refresh := f.prepareForTest(t, q, "needs_owner")
	if refresh.Previous != p.Image {
		t.Fatal("missing previous approval")
	}
	hash := strings.Repeat("a", 64)
	cfg := policy{HostID: f.id, SessionImage: f.image,
		Candidate: &candidatePolicy{q.Requirements, refresh.ID, f.image, *q.Artifact, hash},
		Console:   &consolePolicy{Nodes: []string{"nOwner"}, SHA256: hash, Projects: map[string]projectRule{q.Image: {q.AppName, q.TeamID, q.BundleID, q.Permissions, hash}}}}
	write(t, f.policyFile, encode(policyFile{policy: cfg, Sessions: new(true)}))
	ref = encode(requestRef{f.id, refresh.ID})
	for _, method := range []string{attend, "mac_test.console"} {
		if _, e := testclient.Call(t, f.c, method, ref); e == nil || !strings.Contains(e.Message, "previous approval changed") || strings.Contains(e.Message, refresh.ID) || !absent(f.workspace) {
			t.Fatalf("stale request accepted or wrong guidance for %s", method)
		}
	}
}

func TestRequestAfterBaseChange(t *testing.T) {
	f, q := approvalFixture(t)
	req := f.prepareForTest(t, q, "needs_owner")
	old := encode(requestRef{f.id, req.ID})
	cfg := policyFile{policy: policy{HostID: f.id, SessionImage: imagePrefix + strings.Repeat("f", 64)}, Sessions: new(true)}
	write(t, f.policyFile, encode(cfg))
	if _, e := testclient.Call(t, f.c, "mac_test.prepare", encode(prepareCall{q, &req.ID})); e == nil || !strings.Contains(e.Message, "clean base changed") || strings.Contains(e.Message, req.ID) {
		t.Fatal("continued after base change")
	}
	if got := f.inventory(t).Pending[0]; got.ID != req.ID || got.State != "base_changed" || !strings.Contains(got.Next, "cancel") {
		t.Fatal("silently rebound old request")
	}
	if _, e := testclient.Call(t, f.c, attend, old); e == nil || !absent(f.workspace) {
		t.Fatal("stale request used")
	}
	if _, e := testclient.Call(t, f.c, "mac_test.cancel_preparation", old); e != nil {
		t.Fatal(e)
	}
	f.image = cfg.SessionImage
	if got := f.prepareForTest(t, q, "needs_owner"); got.ID == req.ID || got.Clean != cfg.SessionImage {
		t.Fatal("failed to renew request")
	}
}

func TestPersistentRequests(t *testing.T) {
	f, q := approvalFixture(t)
	waiting := q
	waiting.Artifact = nil
	req := f.prepareForTest(t, waiting, "needs_build")
	ref := encode(requestRef{f.id, req.ID})
	for _, change := range []func(*prepareParams){
		func(p *prepareParams) { p.HostID = "other" },
		func(p *prepareParams) { p.Image = "clean"; p.Permissions = nil },
		func(p *prepareParams) { p.Permissions = []string{"other"} },
		func(p *prepareParams) { p.AppName = "Other.app" },
		func(p *prepareParams) { p.Artifact = new(demo("other")) },
	} {
		wrong := q
		change(&wrong)
		if _, e := testclient.Call(t, f.c, "mac_test.prepare", encode(prepareCall{wrong, &req.ID})); e == nil {
			t.Fatal("request rebound")
		}
	}
	for range 2 {
		if got := f.prepareForTest(t, q, "needs_owner", req.ID); got.ID != req.ID {
			t.Fatal("duplicate request")
		}
	}
	// A new host object must find the same durable request with no job.
	cold := &host{id: f.id, home: f.home}
	if db, e := cold.records(); e != nil || len(db.Requests) != 1 || db.Requests[0].ID != req.ID {
		t.Fatal("lost after restart")
	}
	if _, e := testclient.Call(t, f.c, attend, ref); e == nil {
		t.Fatal("request authorized its own inputs")
	}
	if inv := f.inventory(t); len(inv.Pending) != 1 || inv.Active || !absent(f.workspace) || !absent(filepath.Join(f.root, "calls")) {
		t.Fatal("waiting held the slot")
	}
	raw, e := testclient.Call(t, f.c, "mac_test.preflight", `{"host":"@self","image":"clean"}`)
	var got selection
	if e != nil || json.Unmarshal(raw, &got) != nil || got.Selected == nil {
		t.Fatal("clean blocked")
	}
	if snap := testclient.Wait(t, f.c, testclient.StartJob(t, f.c, validate, encode(params{HostID: f.id}))); snap.State != job.Succeeded {
		t.Fatal("clean validation blocked", snap)
	}
	if _, e := testclient.Call(t, f.c, "mac_test.cancel_preparation", ref); e != nil {
		t.Fatal(e)
	}
	if inv := f.inventory(t); len(inv.Pending) != 0 {
		t.Fatal(inv)
	}
	if _, e := testclient.Call(t, f.c, attend, ref); e == nil {
		t.Fatal("accepted canceled request")
	}
}

const fakeAttendance = `
 "run --net-fd=3 --no-audio --no-clipboard probe")
   printf 'discard' >&3
   touch booted
   while [ ! -e confirmed ]; do sleep 0.02; done
   rm -f received index booted
   if [ -e ../interrupted ]; then exit 9; fi
   exit 0 ;;
 "exec -i probe /bin/dd of="*"/install.sh"|"exec -i probe /bin/dd of="*"/Approve.command") cat > staged ;;
 "exec probe /usr/bin/shasum -a 256 "*"/install.sh"|"exec probe /usr/bin/shasum -a 256 "*"/Approve.command")
   if command -v shasum >/dev/null; then s=$(shasum -a 256 staged); else s=$(sha256sum staged); fi
   echo "${s%% *}  $6" ;;
 "exec probe /bin/chmod 700 "*"/Approve.command") ;;
 "exec probe /usr/bin/open "*"/Approve.command") test ! -e launched; touch done ;;
 "exec probe /bin/test -f "*"/done") test -f done ;;
 "exec probe /usr/bin/touch "*"/confirmed") touch confirmed ;;
`

func TestAttendedCandidate(t *testing.T) {
	for _, failure := range []string{"interrupted", "retained", "no-grant", ""} {
		t.Run("shutdown-"+failure, func(t *testing.T) {
			f, q := approvalFixture(t)
			req := f.prepareForTest(t, q, "needs_owner")
			ref := encode(requestRef{f.id, req.ID})
			cfg, ok := f.policy()
			if !ok {
				t.Fatal("fixture")
			}
			cfg.Base = ""
			installer := "reviewed guest script"
			cfg.Candidate = &candidatePolicy{q.Requirements, req.ID, req.Clean, *req.Artifact, fmt.Sprintf("%x", sha256.Sum256([]byte(installer)))}
			set := func() { write(t, f.policyFile, encode(policyFile{policy: cfg, Sessions: new(true)})) }
			set()
			path := filepath.Join(f.home, ".config/atelier/mac-test-demo.sh")
			write(t, path, "changed installer")
			if snap := testclient.Wait(t, f.c, testclient.StartJob(t, f.c, attend, ref)); snap.State != job.Failed || !absent(f.workspace) || !absent(filepath.Join(f.root, "calls")) {
				t.Fatal("unreviewed inputs ran")
			}
			write(t, path, installer)
			driver := strings.Replace(fakeTart, fakeActions, fakeAttendance+fakeActions, 1)
			write(t, f.tart, fakePull+strings.ReplaceAll(driver, "../vms/golden/$name", "$source/$name"))
			write(t, filepath.Join(f.root, "expected-build"), q.Artifact.Build+"\n")
			if failure != "" {
				write(t, filepath.Join(f.root, failure), "")
			}
			snap := testclient.Wait(t, f.c, testclient.StartJob(t, f.c, attend, ref))
			var r result
			if json.Unmarshal(snap.Result, &r) != nil || !r.Clean || !absent(f.workspace) || !absent(f.stage) || snap.LogLines != 0 || strings.Contains(encode(snap), "sensitive-") {
				t.Fatalf("cleanup/leak: %s %v", snap.Result, snap.Error)
			}
			inv := f.inventory(t)
			calls, _ := os.ReadFile(filepath.Join(f.root, "calls"))
			if strings.Contains(string(calls), "--vnc") || !strings.Contains(string(calls), "run --net-fd=3 --no-audio --no-clipboard probe") || strings.Contains(string(calls), "initial-capture") {
				t.Fatal("unsafe launch")
			}
			if failure != "" {
				want := "shutdown_or_snapshot"
				if failure == "no-grant" {
					want = "app_accessibility"
				}
				if failure == "retained" {
					want = "preparation_removed"
					if strings.Contains(string(calls), "/usr/bin/open -n /Applications/Demo App.app") {
						t.Fatal("launched before checking removal")
					}
				}
				if snap.State != job.Failed || r.Failed != want || len(inv.Local) != 0 || len(inv.Pending) != 1 || inv.Images["clean"].Image != f.image {
					t.Fatalf("%s: %s %v", failure, snap.Result, snap.Error)
				}
				return
			}
			if snap.State != job.Succeeded || !localImage(r.Image) || !slices.Contains(r.Passed, "preparation_removed") || !slices.Contains(r.Passed, "app_accessibility") || len(inv.Local) != 1 || len(inv.Pending) != 0 || len(inv.Images) != 1 || !strings.Contains(string(calls), "--no-graphics probe") {
				t.Fatalf("candidate: %s %v", snap.Result, snap.Error)
			}
			if _, e := testclient.Call(t, f.c, attend, ref); e == nil {
				t.Fatal("completed request reused")
			}
			if _, e := testclient.Call(t, f.c, "mac_test.prepare", encode(prepareCall{q, &req.ID})); e == nil || len(f.inventory(t).Pending) != 0 {
				t.Fatal("continued completed request")
			}
			cfg.Candidate = nil
			cfg.Approvals = map[string]approval{"demo": {r.Image, q.TeamID, q.BundleID, q.Permissions}}
			set()
			check := func(state string) {
				raw, e := testclient.Call(t, f.c, "mac_test.preflight", encode(projectTarget{Requirements: q.Requirements, Host: "@self"}))
				var got selection
				if e != nil || json.Unmarshal(raw, &got) != nil || len(got.Checked) != 1 || got.Checked[0].State != state {
					t.Fatalf("%s %v", raw, e)
				}
			}
			discover := func(want string) {
				t.Helper()
				raw, e := testclient.Call(t, f.c, "mac_test.ready", "{}")
				var got readiness
				if e != nil || json.Unmarshal(raw, &got) != nil || got.Choices[q.Image].Image != want {
					t.Fatalf("discovery %s %v", raw, e)
				}
			}
			check("ready")
			discover(r.Image)
			// Activate only through the owner's file. Reuse the installed image with
			// two different pinned builds and a new guest on each call.
			for _, build := range []string{"404", "405", "406"} {
				if err := os.RemoveAll(filepath.Join(f.root, "fake")); err != nil {
					t.Fatal(err)
				}
				p := prepareFakeApp(t, f)
				p.Network = offline
				p.Permissions = preapproved
				p.Approval = new(q.Image)
				p.Image = r.Image
				p.Artifact = demo(build)
				p.Artifact.Build = build
				write(t, filepath.Join(f.home, "atelier-mac-test/apps/Demo.zip"), build)
				write(t, filepath.Join(f.root, "digest"), p.Artifact.SHA256)
				write(t, filepath.Join(f.root, "expected-build"), build+"\n")
				flag := filepath.Join(f.root, "denied-grant")
				if build == "404" {
					write(t, flag, "")
				}
				id := testclient.StartJob(t, f.c, run, encode(p))
				if build == "404" {
					snap := testclient.Wait(t, f.c, id)
					var failed result
					if snap.State != job.Failed || json.Unmarshal(snap.Result, &failed) != nil || !failed.Clean || failed.DeniedCheck != "accessibility" || f.inventory(t).Denials[r.Image][p.Artifact.SHA256] != "app_accessibility" {
						t.Fatal("missing local denial", string(snap.Result))
					}
					f.noScreenshots(t, snap, failed)
					if err := os.Remove(flag); err != nil {
						t.Fatal(err)
					}
					if _, e := testclient.Call(t, f.c, run, encode(p)); e == nil {
						t.Fatal("retried locally denied ZIP")
					}
					check("ready")
					continue
				}
				f.stopReady(t, id)
				snap := testclient.Wait(t, f.c, id)
				var tested result
				if snap.State != job.Succeeded || json.Unmarshal(snap.Result, &tested) != nil || !tested.Clean || tested.VerifiedArtifact == nil || tested.VerifiedArtifact.Build != build || !slices.Contains(tested.Passed, "app_accessibility") || !absent(f.workspace) {
					t.Fatalf("reuse %s %v", snap.Result, snap.Error)
				}
			}
			if len(f.inventory(t).Denials) != 0 {
				t.Fatal("verified local build did not clear denial")
			}
			cfg.SessionImage = imagePrefix + strings.Repeat("f", 64)
			set()
			check("refresh")
			discover("")
			cfg.SessionImage = f.image
			remove := encode(removal{f.id, r.Image})
			cfg.Retire = r.Image
			set()
			if _, e := testclient.Call(t, f.c, "mac_test.remove_image", remove); e == nil {
				t.Fatal("removed selected image")
			}
			cfg.Approvals = nil
			set()
			if _, e := testclient.Call(t, f.c, "mac_test.remove_image", remove); e != nil {
				t.Fatal(e)
			}
			if inv := f.inventory(t); len(inv.Local) != 0 || inv.Images["clean"].Image != f.image {
				t.Fatal(inv)
			}
		})
	}
}

// These malformed internal plans cannot be expressed by RPC. Run the real
// clone validation job to ensure neither case falls through to app launch.
func TestDetachedVerificationRequiresRemovalPath(t *testing.T) {
	for name, path := range map[string]*string{"nil": nil, "empty": new("")} {
		t.Run(name, func(t *testing.T) {
			f, p := appFixture(t)
			base := lockBase(f.dest)
			if base == nil {
				t.Fatal("missing fixture base")
			}
			defer base.close()
			engine := job.NewEngine(t.Context(), nil)
			if err := engine.Restore(filepath.Join(t.TempDir(), "jobs.json"), f.id, func(err error) { t.Error(err) }); err != nil {
				t.Fatal(err)
			}
			initial := result{Network: offline, Session: &session{}, Image: p.Image}
			snap, err := engine.StartRecorded(attend, initial, func(ctx context.Context, j *job.Job) (any, error) {
				return f.validateClone(ctx, j, base, &p.Artifact, p.Artifact.read(f.home), initial, &plan{verifyRemoval: path})
			})
			if err != nil {
				t.Fatal(err)
			}
			engine.Wait()
			snap, err = engine.Get(snap.JobID, false)
			var r result
			calls, readErr := os.ReadFile(filepath.Join(f.root, "calls"))
			if err != nil || json.Unmarshal(snap.Result, &r) != nil || readErr != nil || snap.State != job.Failed || r.Failed != "preparation_removed" || !r.Clean || !absent(f.workspace) || strings.Contains(string(calls), "/usr/bin/open -n /Applications/Demo App.app") {
				t.Fatalf("invalid removal path reached launch or failed at %s", r.Failed)
			}
		})
	}
}
