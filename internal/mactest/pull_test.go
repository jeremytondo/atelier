package mactest

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
)

const challenge = `Bearer realm="https://ghcr.io/token",service="ghcr.io",scope="repository:jeremytondo/atelier-macos-27:pull"`

type registryFixture struct {
	image, header string
	status        int
}

func (f registryFixture) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != "GET" || req.URL.String() != "https://ghcr.io/v2/"+repository+"/manifests/"+strings.Split(f.image, "@")[1] || req.Header.Get("Authorization") != "" {
		return nil, fmt.Errorf("sensitive-request")
	}
	return &http.Response{StatusCode: f.status, Header: http.Header{"Www-Authenticate": {f.header}}, Body: io.NopCloser(strings.NewReader("sensitive-body"))}, nil
}

const fakeGH = `#!/bin/sh
set -eu
test "$HOME" -ef .
test -z "${GH_TOKEN:-}${GITHUB_TOKEN:-}${GH_HOST:-}${GH_CONFIG_DIR:-}${DEBUG:-}${GH_DEBUG:-}${TART_REGISTRY_PASSWORD:-}"
test "$GH_PROMPT_DISABLED" = 1
echo "$*" >> .tart/gh-calls
echo sensitive-auth >&2
case "$*" in
 "api --hostname github.com --include --jq .login user")
    scopes=read:packages
    if [ -e .tart/no-read ]; then scopes=repo; fi
    printf 'HTTP/2.0 200 OK\nX-OAuth-Scopes: %s\r\n\r\nprivate-account\n' "$scopes" ;;
 "auth token --hostname github.com --user private-account") echo sensitive-credential ;;
 *) exit 1 ;;
esac
`

const fakePull = `#!/bin/sh
set -eu
if [ "$1" = pull ]; then
 test "$#" = 2 && test "$2" = "$(cat ../image)"
 test "$TART_HOME" -ef .
 test "$HOME" -ef client
 test "$CFFIXED_USER_HOME" -ef client
 test "$TMPDIR" -ef client/tmp
 test "$TART_NO_AUTO_PRUNE" = 1
 test "$TART_REGISTRY_HOSTNAME" = ghcr.io
 test "$TART_REGISTRY_USERNAME" = private-account
 test "$TART_REGISTRY_PASSWORD" = sensitive-credential
 test -z "${GH_TOKEN:-}${GITHUB_TOKEN:-}${GH_HOST:-}${GH_CONFIG_DIR:-}${DEBUG:-}${GH_DEBUG:-}"
 echo "$*" >> ../calls
 echo sensitive-pull >&2
 echo "$TART_REGISTRY_PASSWORD"
 if [ -e ../pause-pull ]; then touch ../paused; exec /bin/sleep 60; fi
 if [ -e ../partial ]; then
   mkdir tmp/partial
   cp ../payload/manifest.json tmp/partial/
   echo sensitive-disk > tmp/partial/disk.img
   if [ -e ../hold ]; then
     trap 'touch ../interrupted; if [ -e ../force ]; then exec /bin/sleep 60; fi; while [ -e ../hold ]; do sleep 0.01; done; exit 1' INT
     touch ../paused
     while :; do sleep 0.01; done
   fi
   exit 1
 fi
 test ! -e ../pull-error
 dst="cache/OCIs/ghcr.io/jeremytondo/atelier-macos-27/${2#*@}"
 mkdir -m 0700 "$dst"
 cp ../payload/* "$dst/"
 touch "$dst/.explicitly-pulled"
 if [ -e ../unsafe-record ]; then chmod 0770 "$dst"; fi
 if [ -e ../foreign ]; then touch tmp/foreign; fi
 exit 0
fi
test -z "${TART_REGISTRY_HOSTNAME:-}${TART_REGISTRY_USERNAME:-}${TART_REGISTRY_PASSWORD:-}${CFFIXED_USER_HOME:-}"
source=../payload
if [ -e ../partial ]; then source=../vms/golden; fi
`

type pullTest struct {
	*host
	c                                      *client.Client
	reg                                    *rpc.Registry
	image, request, root, dest, policyFile string
}

func pullFixture(t *testing.T) *pullTest {
	t.Helper()
	h, c, _, reg := fixture(t)
	// testing.TempDir inherits the process umask. The service requires
	// an owner-controlled home for both the gh binary and confinement.
	if err := os.Chmod(h.home, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GH_HOST", "elsewhere.invalid")
	t.Setenv("GITHUB_TOKEN", "sensitive-override")
	t.Setenv("GH_CONFIG_DIR", "/foreign")
	t.Setenv("TART_REGISTRY_PASSWORD", "another-override")
	h.capacity = func(string) bool { return true }
	root := filepath.Dir(h.stage)
	fakeSandbox(t, h)
	gh := filepath.Join(h.home, ".local/share/mise/installs/gh")
	bin := filepath.Join(gh, "2.99.0/gh_2.99.0_macOS_arm64/bin/gh")
	write(t, bin, fakeGH)
	if os.Chmod(bin, 0700) != nil || os.Symlink("2.99.0", filepath.Join(gh, "latest")) != nil {
		t.Fatal("gh fixture")
	}
	write(t, h.tart, fakePull+strings.ReplaceAll(fakeTart, "../vms/golden/$name", "$source/$name"))
	config, nvram, disk := `{"os":"darwin","candidate":true}`, "nvram", "diskpart"
	manifest := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","layers":[
{"mediaType":"%sconfig.v1","size":%d,"digest":"sha256:%x"},
{"mediaType":"%sdisk.v2","annotations":{"%suncompressed-size":"4","%suncompressed-content-digest":"sha256:%x"}},
{"mediaType":"%sdisk.v2","annotations":{"%suncompressed-size":"4","%suncompressed-content-digest":"sha256:%x"}},
{"mediaType":"%snvram.v1","size":%d,"digest":"sha256:%x"}]}`, layerType, len(config), sha256.Sum256([]byte(config)), layerType, annotation, annotation, sha256.Sum256([]byte("disk")), layerType, annotation, annotation, sha256.Sum256([]byte("part")), layerType, len(nvram), sha256.Sum256([]byte(nvram)))
	for name, contents := range map[string]string{"manifest.json": manifest, "config.json": config, "disk.img": disk, "nvram.bin": nvram} {
		write(t, filepath.Join(root, "payload", name), contents)
	}
	image := fmt.Sprintf("%s%x", imagePrefix, sha256.Sum256([]byte(manifest)))
	h.transport = registryFixture{image, challenge, 401}
	write(t, filepath.Join(root, "image"), image)
	pin := demo("signed")
	write(t, filepath.Join(h.home, "atelier-mac-test/apps/Demo.zip"), "signed")
	write(t, filepath.Join(root, "digest"), pin.SHA256)
	p := policy{HostID: h.id, Base: "golden", Image: image}
	path := filepath.Join(h.home, ".config/atelier/mac-test.json")
	raw, _ := json.Marshal(p)
	write(t, path, string(raw))
	return &pullTest{h, c, reg, image, h.request(pin), root, filepath.Join(root, "vms", destination(p.Image)), path}
}

func (f *pullTest) wait(t *testing.T, id string) (job.Snapshot, result) {
	t.Helper()
	return f.checkedResult(t, testclient.Wait(t, f.c, id))
}

func (f *pullTest) checkedResult(t *testing.T, snap job.Snapshot) (job.Snapshot, result) {
	t.Helper()
	raw, _ := json.Marshal(snap)
	var r result
	if json.Unmarshal(snap.Result, &r) != nil || r.Image != f.image || snap.LogLines != 0 || strings.Contains(string(raw), "sensitive-") || strings.Contains(string(raw), "private-account") {
		t.Fatalf("unsafe or missing evidence %s", raw)
	}
	return snap, r
}

func TestPullAndSelectOffline(t *testing.T) {
	for _, first := range []bool{true, false} {
		t.Run(fmt.Sprint("first=", first), func(t *testing.T) {
			f := pullFixture(t)
			if first {
				if os.RemoveAll(filepath.Join(f.root, "vms/golden")) != nil {
					t.Fatal("remove fixture")
				}
				write(t, f.policyFile, `{"host_id":"`+f.id+`","image":"`+f.image+`"}`)
			}
			before, _ := os.ReadFile(f.policyFile)
			if _, e := testclient.Call(t, f.c, "mac_test.status", ""); e != nil || !absent(filepath.Join(f.root, "gh-calls")) {
				t.Fatal(e)
			}
			snap, r := f.wait(t, testclient.StartJob(t, f.c, pull, f.request))
			after, _ := os.ReadFile(f.policyFile)
			if snap.State != job.Succeeded || !r.Clean || r.DeveloperIDAssessment != "accepted" || r.VerifiedArtifact == nil || r.InstalledBase != filepath.Base(f.dest) || string(before) != string(after) || !absent(f.stage) || !absent(f.workspace) {
				t.Fatalf("bad pull: %s %s", snap.State, snap.Result)
			}
			if !first {
				old, _ := os.ReadFile(filepath.Join(f.root, "vms/golden/disk.img"))
				if string(old) != `{"os":"darwin"}` {
					t.Fatal("changed working base")
				}
			}
			if _, e := testclient.Call(t, f.c, pull, f.request); e == nil || e.Data.Code != rpc.CodeRefused {
				t.Fatal("overwrote digest")
			}
			write(t, f.policyFile, `{"host_id":"`+f.id+`","base":"`+r.InstalledBase+`"}`)
			// Reset the fake guest for the next disposable clone.
			if err := os.RemoveAll(filepath.Join(f.root, "fake")); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(f.ghBinary()); err != nil {
				t.Fatal(err)
			}
			if snap := testclient.Wait(t, f.c, testclient.StartJob(t, f.c, validate, `{"host_id":"`+f.id+`"}`)); snap.State != job.Succeeded {
				t.Fatalf("offline: %+v", snap)
			}
			calls, _ := os.ReadFile(filepath.Join(f.root, "calls"))
			checkNoAppInstallOrLaunch(t, string(calls))
			confined, _ := os.ReadFile(filepath.Join(f.root, "sandbox-calls"))
			if string(confined) != "pull\n" || strings.Count(string(calls), "pull ") != 1 || strings.Count(string(calls), "run --net-fd") != 2 {
				t.Fatal(string(calls))
			}
		})
	}
}

func TestPullSlotAndCancellation(t *testing.T) {
	f := pullFixture(t)
	write(t, filepath.Join(f.root, "pause-pull"), "")
	id := testclient.StartJob(t, f.c, pull, f.request)
	testutil.WaitFor(t, 3*time.Second, func() bool { return !absent(filepath.Join(f.root, "paused")) })
	raw, err := testclient.Call(t, f.c, "mac_test.status", "")
	var st status
	if err != nil || json.Unmarshal(raw, &st) != nil || !st.Busy || st.Reason != slotBusy {
		t.Fatalf("pull status: %s %v", raw, err)
	}
	for _, method := range []string{validate, pull} {
		if _, err := testclient.Call(t, f.c, method, f.request); err == nil || err.Data.Code != rpc.CodeUnavailable {
			t.Fatalf("overlapping %s: %v", method, err)
		}
	}
	cancel := `{"job_id":"` + id + `"}`
	for method, params := range map[string]string{pull: f.request, "job.cancel": cancel} {
		if _, err := f.reg.Call(context.Background(), method, json.RawMessage(params)); err == nil || rpc.AsError(err).Data.Code != rpc.CodeRefused {
			t.Fatalf("remote %s: %v", method, err)
		}
	}
	if _, e := testclient.Call(t, f.c, "job.cancel", cancel); e != nil {
		t.Fatal(e)
	}
	snap, r := f.wait(t, id)
	if snap.State != job.Canceled || !r.Clean || !absent(f.stage) || !absent(f.dest) {
		t.Fatalf("cancel: %+v %+v", snap, r)
	}
}

func TestMacTestReservationFailure(t *testing.T) {
	for _, method := range []string{pull, validate} {
		t.Run(method, func(t *testing.T) {
			f := pullFixture(t)
			path := f.workspace
			if method == pull {
				path = f.stage
			}
			// Simulate a workspace appearing after the preflight absence check.
			verify := f.verify
			f.verify = func(ctx context.Context, bin string) bool {
				return verify(ctx, bin) && os.Mkdir(path, 0700) == nil
			}
			snap := testclient.Wait(t, f.c, testclient.StartJob(t, f.c, method, f.request))
			var r result
			if snap.State != job.Failed || json.Unmarshal(snap.Result, &r) != nil || r.Clean || r.Failed != "reservation" ||
				!strings.Contains(r.CleanupError, "~/.tart/"+filepath.Base(path)) || absent(path) {
				t.Fatal(string(snap.Result))
			}
		})
	}
}

func TestPullAdmission(t *testing.T) {
	f := pullFixture(t)
	refuse := func(args string, code rpc.ErrorCode) {
		t.Helper()
		if _, e := testclient.Call(t, f.c, pull, args); e == nil || e.Data.Code != code {
			t.Fatalf("wanted %s, got %v", code, e)
		}
	}
	refuse(strings.Replace(f.request, f.id, "other", 1), rpc.CodeRefused)
	refuse(`{"host_id":"`+f.id+`"}`, rpc.CodeBadRequest)
	for _, field := range []string{"image", "base", "token", "args", "env"} {
		refuse(strings.TrimSuffix(f.request, "}")+`,"`+field+`":"caller"}`, rpc.CodeBadRequest)
	}
	original, _ := os.ReadFile(f.policyFile)
	write(t, f.policyFile, encode(policy{HostID: f.id, Image: f.image, AllowStandardNetwork: true}))
	refuse(f.request, rpc.CodeRefused)
	for _, value := range []string{"", "ghcr.io/" + repository + ":latest", strings.ToUpper(f.image), f.image + "/suffix", strings.Replace(f.image, "jeremytondo", "unknown", 1), "https://" + f.image} {
		write(t, f.policyFile, strings.Replace(string(original), f.image, value, 1))
		// Empty image is the old local-only policy.
		refuse(f.request, rpc.CodeRefused)
	}
	// Refuse a pull targeting the selected digest even if its VM is absent.
	write(t, f.policyFile, encode(policyFile{policy: policy{HostID: f.id, SessionImage: f.image, Image: f.image}, Sessions: new(true)}))
	refuse(f.request, rpc.CodeRefused)
	named := policy{HostID: f.id, SessionImage: imagePrefix + strings.Repeat("a", 64), Image: f.image,
		Approvals: map[string]approval{"demo": {f.image, "12345ABCDE", "org.example.Demo", []string{"accessibility"}}}}
	write(t, f.policyFile, encode(policyFile{policy: named, Sessions: new(true)}))
	if _, ok := f.policy(); !ok {
		t.Fatal("invalid named policy")
	}
	refuse(f.request, rpc.CodeRefused)
	write(t, f.policyFile, string(original))
	f.capacity = func(string) bool { return false }
	refuse(f.request, rpc.CodeUnavailable)
	f.capacity = func(string) bool { return true }
	installs := filepath.Join(f.home, ".local/share/mise/installs")
	if err := os.Chmod(installs, 0777); err != nil {
		t.Fatal(err)
	}
	refuse(f.request, rpc.CodeUnavailable)
	if err := os.Chmod(installs, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f.ghBinary(), 0777); err != nil {
		t.Fatal(err)
	}
	refuse(f.request, rpc.CodeUnavailable)
	if !absent(f.stage) || !absent(filepath.Join(f.root, "gh-calls")) || !absent(filepath.Join(f.root, "calls")) {
		t.Fatal("work before admission")
	}
}

func TestPullRejectsUntrustedChallenge(t *testing.T) {
	for _, tc := range []struct {
		name, header string
		status       int
	}{
		{"redirect", challenge, 302}, {"public", challenge, 200},
		{"realm", strings.Replace(challenge, "https://ghcr.io/token", "https://other.invalid/token", 1), 401},
		{"scope", strings.Replace(challenge, repository, "other/image", 1), 401},
		{"service", strings.Replace(challenge, `service="ghcr.io"`, `service="foreign"`, 1), 401},
		{"write", strings.Replace(challenge, ":pull", ":pull,push", 1), 401},
		{"extra", challenge + `,realm="https://other.invalid/token"`, 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := pullFixture(t)
			f.transport = registryFixture{f.image, tc.header, tc.status}
			snap, r := f.wait(t, testclient.StartJob(t, f.c, pull, f.request))
			if snap.State != job.Failed || !r.Clean || r.Failed != "ghcr_challenge" || !absent(filepath.Join(f.root, "gh-calls")) || !absent(filepath.Join(f.root, "calls")) {
				t.Fatal(string(snap.Result))
			}
		})
	}
}

func TestPullFailure(t *testing.T) {
	for _, tc := range []struct {
		flag, failed string
		clean        bool
	}{
		{"no-read", "pull_digest", true}, {"pull-error", "pull_digest", true},
		{"payload/manifest.json", "verify_image", false}, {"payload/nvram.bin", "verify_image", false},
		{"unsafe-record", "verify_image", false}, {"payload/disk.img", "verify_image", false}, {"foreign", "verify_image", false},
		{"stapled-rejected", "gatekeeper_execute", true}, {"wrong-quit", "quit_textedit", true},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			f := pullFixture(t)
			write(t, filepath.Join(f.root, tc.flag), "unexpected")
			snap, r := f.wait(t, testclient.StartJob(t, f.c, pull, f.request))
			if snap.State != job.Failed || r.Failed != tc.failed || r.Clean != tc.clean || (r.CleanupError == "") != tc.clean || !absent(f.stage) || absent(filepath.Join(f.root, residue)) != tc.clean || !absent(f.workspace) || !absent(f.dest) || r.InstalledBase != "" {
				t.Fatal(string(snap.Result))
			}
			calls, _ := os.ReadFile(filepath.Join(f.root, "calls"))
			checkNoAppInstallOrLaunch(t, string(calls))
			if tc.flag == "no-read" && len(calls) != 0 || tc.flag == "foreign" && absent(filepath.Join(f.root, residue, "tmp/foreign")) || tc.flag != "stapled-rejected" && tc.flag != "wrong-quit" && strings.Contains(string(calls), "run --net-fd") {
				t.Fatal("unexpected work or cleanup")
			}
			if old, _ := os.ReadFile(filepath.Join(f.root, "vms/golden/disk.img")); string(old) != `{"os":"darwin"}` {
				t.Fatal("damaged working base")
			}
		})
	}
}

func TestPullAPFSClone(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("requires APFS cloning")
	}
	// Both clone steps use real fclonefileat on tiny fixtures. Cloning
	// the probe must leave the verified candidate's timestamps stable.
	f := pullFixture(t)
	f.cloneFile = cloneFile
	snap, r := f.wait(t, testclient.StartJob(t, f.c, pull, f.request))
	if snap.State != job.Succeeded || !r.Clean || r.InstalledBase != filepath.Base(f.dest) {
		t.Fatal(string(snap.Result))
	}
}

func TestPullCandidateChanged(t *testing.T) {
	for _, mode := range []string{"replace", "resize", "restore-mtime", "chmod"} {
		t.Run(mode, func(t *testing.T) {
			f := pullFixture(t)
			pause := filepath.Join(f.root, "pause-set")
			write(t, pause, "")
			id := testclient.StartJob(t, f.c, pull, f.request)
			testutil.WaitFor(t, 3*time.Second, func() bool { return !absent(filepath.Join(f.root, "paused")) })
			disk := filepath.Join(f.stage, "candidate/disk.img")
			before, err := os.Stat(disk)
			if err != nil {
				t.Fatal(err)
			}
			value := "unverified"
			switch mode {
			case "replace":
				if err := os.Remove(disk); err != nil {
					t.Fatal(err)
				}
				write(t, disk, value)
			case "resize":
				write(t, disk, value)
			case "chmod":
				value = "diskpart"
				if err := os.Chmod(disk, 0400); err != nil {
					t.Fatal(err)
				}
			case "restore-mtime":
				value = "altered!"
				write(t, disk, value)
				if err := os.Chtimes(disk, before.ModTime(), before.ModTime()); err != nil {
					t.Fatal(err)
				}
				after, err := os.Stat(disk)
				if err != nil || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
					t.Fatal("failed to reproduce matching size and mtime")
				}
			}
			if err := os.Remove(pause); err != nil {
				t.Fatal(err)
			}
			snap, r := f.wait(t, id)
			calls, _ := os.ReadFile(filepath.Join(f.root, "calls"))
			contents, _ := os.ReadFile(disk)
			if snap.State != job.Failed || r.Clean || r.CleanupError == "" || r.InstalledBase != "" || !absent(f.dest) || string(contents) != value || strings.Contains(string(calls), "run --net-fd") {
				t.Fatalf("candidate changed: %s %s", snap.Result, calls)
			}
		})
	}
}

func TestPullNoClobber(t *testing.T) {
	f := pullFixture(t)
	pause := filepath.Join(f.root, "pause-set")
	write(t, pause, "")
	id := testclient.StartJob(t, f.c, pull, f.request)
	testutil.WaitFor(t, 3*time.Second, func() bool { return !absent(filepath.Join(f.root, "paused")) })
	// Even an empty directory can be overwritten by an ordinary rename.
	if err := os.Mkdir(f.dest, 0700); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(f.dest)
	if err := os.Remove(pause); err != nil {
		t.Fatal(err)
	}
	snap, r := f.wait(t, id)
	after, err := os.Stat(f.dest)
	if err != nil || !os.SameFile(before, after) || snap.State != job.Failed || !r.Clean || r.Failed != "install_base" || r.InstalledBase != "" {
		t.Fatal(string(snap.Result))
	}
}

func TestPullPartialRefreshOffline(t *testing.T) {
	for _, mode := range []string{"failure", "cancel", "force"} {
		t.Run(mode, func(t *testing.T) {
			f := pullFixture(t)
			write(t, filepath.Join(f.root, "partial"), "")
			hold := filepath.Join(f.root, "hold")
			want := job.Failed
			if mode == "force" {
				write(t, filepath.Join(f.root, "force"), "")
			}
			if mode != "failure" {
				write(t, hold, "")
				want = job.Canceled
			}
			id := testclient.StartJob(t, f.c, pull, f.request)
			if mode != "failure" {
				testutil.WaitFor(t, 3*time.Second, func() bool { return !absent(filepath.Join(f.root, "paused")) })
				canceled := make(chan error, 1)
				go func() {
					_, err := f.c.Call(t.Context(), "job.cancel", json.RawMessage(`{"job_id":"`+id+`"}`))
					canceled <- err
				}()
				testutil.WaitFor(t, 2*time.Second, func() bool { return !absent(filepath.Join(f.root, "interrupted")) })
				if _, err := testclient.Call(t, f.c, validate, f.request); err == nil || err.Data.Code != rpc.CodeUnavailable {
					t.Fatal("slot released before pull stopped")
				}
				if mode == "cancel" {
					if err := os.Remove(hold); err != nil {
						t.Fatal(err)
					}
				}
				if err := <-canceled; err != nil {
					t.Fatal(err)
				}
			}
			snap, r := f.wait(t, id)
			if snap.State != want || r.Clean || r.Failed != "pull_digest" || !strings.Contains(r.CleanupError, residue) || !absent(f.stage) || !absent(f.dest) {
				t.Fatalf("partial pull: %s %s", snap.State, snap.Result)
			}
			if _, err := testclient.Call(t, f.c, pull, f.request); err == nil || err.Data.Code != rpc.CodeUnavailable || !strings.Contains(err.Message, residue) {
				t.Fatalf("second download: %v", err)
			}
			f.transport = nil
			if err := os.Remove(f.ghBinary()); err != nil {
				t.Fatal(err)
			}
			snap = testclient.Wait(t, f.c, testclient.StartJob(t, f.c, validate, f.request))
			dir := filepath.Join(f.root, residue)
			info, err := os.Lstat(dir)
			disk, _ := os.ReadFile(filepath.Join(dir, "tmp/partial/disk.img"))
			if err != nil || info.Mode().Perm() != 0700 || string(disk) != "sensitive-disk\n" || snap.State != job.Succeeded || !absent(f.workspace) {
				t.Fatalf("offline validation: %s %s", snap.State, snap.Result)
			}
		})
	}
}

func TestPullUncertainWorkspaceBlocksValidation(t *testing.T) {
	for _, mode := range []string{"replaced", "vm", "collision"} {
		t.Run(mode, func(t *testing.T) {
			f := pullFixture(t)
			write(t, filepath.Join(f.root, "pause-pull"), "")
			id := testclient.StartJob(t, f.c, pull, f.request)
			testutil.WaitFor(t, 3*time.Second, func() bool { return !absent(filepath.Join(f.root, "paused")) })
			tmp := filepath.Join(f.stage, "tmp")
			switch mode {
			case "replaced":
				if err := os.Rename(tmp, tmp+"-moved"); err != nil {
					t.Fatal(err)
				}
			case "vm":
				write(t, filepath.Join(f.stage, "vms/probe/config.json"), "foreign")
			case "collision":
				write(t, filepath.Join(f.root, residue, "marker"), "foreign")
			}
			write(t, filepath.Join(tmp, "file"), "foreign")
			if _, err := testclient.Call(t, f.c, "job.cancel", `{"job_id":"`+id+`"}`); err != nil {
				t.Fatal(err)
			}
			snap, r := f.wait(t, id)
			file, _ := os.ReadFile(filepath.Join(tmp, "file"))
			if snap.State != job.Canceled || r.Clean || r.CleanupError == "" || string(file) != "foreign" {
				t.Fatal(string(snap.Result))
			}
			if _, err := testclient.Call(t, f.c, validate, f.request); err == nil || err.Data.Code != rpc.CodeUnavailable {
				t.Fatalf("admitted with ambiguous ownership: %v", err)
			}
		})
	}
}

func TestPullManifestInstall(t *testing.T) {
	for _, mode := range []string{"new", "reuse", "foreign", "interrupted", "rejected"} {
		t.Run(mode, func(t *testing.T) {
			f := pullFixture(t)
			path := filepath.Join(f.root, filepath.Base(f.dest)+".json")
			manifest, err := os.ReadFile(filepath.Join(f.root, "payload/manifest.json"))
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "reuse":
				write(t, path, string(manifest))
			case "foreign":
				write(t, path, "foreign")
			case "interrupted":
				write(t, filepath.Join(f.root, "pause-set"), "")
			case "rejected":
				write(t, filepath.Join(f.root, "stapled-rejected"), "")
			}
			before, _ := os.Stat(path)
			id := testclient.StartJob(t, f.c, pull, f.request)
			if mode == "interrupted" {
				testutil.WaitFor(t, 3*time.Second, func() bool { return !absent(filepath.Join(f.root, "paused")) })
				if !absent(path) {
					t.Fatal("manifest published before validation")
				}
				if _, e := testclient.Call(t, f.c, "job.cancel", encode(job.CancelParams{JobID: id})); e != nil {
					t.Fatal(e)
				}
			}
			snap, r := f.wait(t, id)
			if !r.Clean {
				t.Fatal(string(snap.Result))
			}
			after, _ := os.Stat(path)
			data, _ := os.ReadFile(path)
			if before != nil && (after == nil || !os.SameFile(before, after)) {
				t.Fatal("overwrote existing manifest")
			}
			switch mode {
			case "foreign":
				if snap.State != job.Failed || string(data) != "foreign" || !absent(f.dest) {
					t.Fatal("overwrote foreign file")
				}
			case "interrupted", "rejected":
				if snap.State == job.Succeeded || !absent(path) || !absent(f.dest) {
					t.Fatal("retained unvalidated image")
				}
			default:
				if snap.State != job.Succeeded || string(data) != string(manifest) || after.Mode().Perm() != 0600 {
					t.Fatal(string(snap.Result))
				}
				if mode == "reuse" {
					return
				}
				// No network, saved login, manual manifest or prior guest state.
				if err := os.Remove(f.ghBinary()); err != nil {
					t.Fatal(err)
				}
				if err := os.RemoveAll(filepath.Join(f.root, "fake")); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(filepath.Join(f.home, "atelier-mac-test/evidence"), 0700); err != nil {
					t.Fatal(err)
				}
				write(t, f.policyFile, encode(policyFile{policy: policy{HostID: f.id, SessionImage: f.image}, Sessions: new(true)}))
				p := prepareFakeApp(t, f)
				p.Network = offline
				id := testclient.StartJob(t, f.c, run, encode(p))
				f.stopReady(t, id)
				snap, r = f.waitSession(t, id)
				if snap.State != job.Succeeded || !r.Clean {
					t.Fatal(string(snap.Result))
				}
			}
		})
	}
}
