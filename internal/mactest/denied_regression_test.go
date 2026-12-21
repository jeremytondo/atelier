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
	p = installApproval(t, f, p, "demo", "test", "microphone")
	p.Network = offline
	f.image = p.Image
	write(t, filepath.Join(f.root, "payload/disk.img"), "testpart")
	// A denial from a different build and an earlier set of required checks
	// must survive both cancellation and a successful Accessibility-only run.
	mic := p
	mic.Artifact = demo("microphone build")
	mic.Artifact.Build = "404"
	stage := func(a artifact, data string) {
		write(t, filepath.Join(f.home, "atelier-mac-test/apps/Demo.zip"), data)
		write(t, filepath.Join(f.root, "digest"), a.SHA256)
		write(t, filepath.Join(f.root, "expected-build"), a.Build+"\n")
	}
	reset := func(path string) {
		t.Helper()
		if os.Remove(path) != nil || os.RemoveAll(filepath.Join(f.root, "fake")) != nil {
			t.Fatal("reset fixture")
		}
		prepareFakeApp(t, f)
	}
	stage(mic.Artifact, "microphone build")
	flag := filepath.Join(f.root, "denied-mic")
	write(t, flag, "")
	first, failed := f.waitSession(t, testclient.StartJob(t, f.c, run, encode(mic)))
	f.noScreenshots(t, first, failed)
	if first.State != job.Failed || !failed.Clean || failed.DeniedCheck != "microphone" {
		t.Fatal("missing microphone denial")
	}
	reset(flag)
	cfg, ok := f.policy()
	if !ok {
		t.Fatal("invalid fixture policy")
	}
	cfg.Base = ""
	a := cfg.Approvals["demo"]
	a.Checks = []string{"accessibility"}
	cfg.Approvals["demo"] = a
	write(t, f.policyFile, encode(policyFile{policy: cfg, Sessions: new(true)}))
	stage(p.Artifact, "signed")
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
		reset(path)
		if flag == "denied-grant" {
			p.Artifact = demo("signed update")
			p.Artifact.Build = "406"
			stage(p.Artifact, "signed update")
		}
		for _, hash := range []string{"", p.Artifact.SHA256} {
			ready := check(hash, "ready")
			if !ready.IdentityMatched || len(ready.Denials) != 2 || ready.Denials[mic.Artifact.SHA256] != "app_microphone" || ready.Denials[denied.Artifact.SHA256] != "app_accessibility" || !strings.Contains(ready.Next, "denial") {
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
	for _, remaining := range []map[string]string{check(denied.Artifact.SHA256, "ready").Denials, f.inventory(t).Denials[p.Image]} {
		if len(remaining) != 1 || remaining[mic.Artifact.SHA256] != "app_microphone" {
			t.Fatal("recovery must clear only the verified check")
		}
	}
	check(mic.Artifact.SHA256, "refresh")
}
