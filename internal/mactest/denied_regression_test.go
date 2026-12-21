package mactest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
)

func TestAppRegressionAfterDenial(t *testing.T) {
	f, p := appFixture(t)
	p = approveApp(t, f, p)
	p.Network = offline
	f.image = p.Image
	write(t, filepath.Join(f.root, "payload/disk.img"), "testpart")
	denied := p
	check := func(hash, state string) readiness {
		t.Helper()
		q := projectTarget{Requirements: Requirements{"demo", []string{"accessibility"}}, Host: "@self", TeamID: p.Artifact.TeamID, BundleID: p.Artifact.BundleID, ArtifactSHA256: hash}
		raw, e := testclient.Call(t, f.c, "mac_test.preflight", encode(q))
		var got selection
		if e != nil || json.Unmarshal(raw, &got) != nil || len(got.Checked) != 1 || got.Checked[0].State != state || got.Checked[0].Image != p.Image || (got.Selected != nil) != (state == "ready") {
			t.Fatalf("preflight %s %v", raw, e)
		}
		return got.Checked[0]
	}
	for _, flag := range []string{"denied-grant", "pause-grant", "no-grant"} {
		path := filepath.Join(f.root, flag)
		write(t, path, "")
		id := testclient.StartJob(t, f.c, run, encode(p))
		want := job.Failed
		if flag == "pause-grant" {
			testutil.WaitFor(t, 10*time.Second, func() bool { return !absent(filepath.Join(f.root, "paused")) })
			if _, e := testclient.Call(t, f.c, "job.cancel", encode(job.CancelParams{JobID: id})); e != nil {
				t.Fatal(e)
			}
			want = job.Canceled
		}
		snap, r := f.waitSession(t, id)
		f.noScreenshots(t, snap, r)
		if snap.State != want || !r.Clean || r.Failed != "app_accessibility" || (r.DeniedCheck == "accessibility") != (flag == "denied-grant") {
			t.Fatal(flag, string(snap.Result))
		}
		if os.Remove(path) != nil || os.RemoveAll(filepath.Join(f.root, "fake")) != nil {
			t.Fatal("reset fixture")
		}
		prepareFakeApp(t, f)
		if flag == "denied-grant" {
			p.Artifact = demo("signed update")
			p.Artifact.Build = "406"
			write(t, filepath.Join(f.home, "atelier-mac-test/apps/Demo.zip"), "signed update")
			write(t, filepath.Join(f.root, "digest"), p.Artifact.SHA256)
			write(t, filepath.Join(f.root, "expected-build"), p.Artifact.Build+"\n")
		}
		for _, hash := range []string{"", p.Artifact.SHA256} {
			ready := check(hash, "ready")
			if !ready.IdentityMatched || len(ready.Denials) != 1 || ready.Denials[denied.Artifact.SHA256] != "app_accessibility" || !strings.Contains(ready.Next, "denial") {
				t.Fatal("missing recovery guidance")
			}
		}
		if !strings.Contains(check(denied.Artifact.SHA256, "refresh").Next, "different signed build") {
			t.Fatal("incorrect recovery")
		}
		if _, e := testclient.Call(t, f.c, run, encode(denied)); e == nil || e.Data.Code != rpc.CodeRefused || !absent(f.workspace) {
			t.Fatal("direct start retried denied ZIP")
		}
	}
	id := testclient.StartJob(t, f.c, run, encode(p))
	f.stopReady(t, id)
	snap, r := f.waitSession(t, id)
	if snap.State != job.Succeeded || !r.Clean || r.VerifiedArtifact == nil || *r.VerifiedArtifact != p.Artifact || !slices.Contains(r.Passed, "app_accessibility") {
		t.Fatal("second build did not pass", string(snap.Result))
	}
	if len(check(denied.Artifact.SHA256, "ready").Denials) != 0 || len(f.inventory(t).Denials) != 0 {
		t.Fatal("denial survived verified recovery")
	}
}
