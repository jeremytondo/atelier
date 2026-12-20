package mactest

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
)

// Simulate only the fixed guest commands. Keep the bytes in the fake
// workspace and compare against the host fixture before returning a digest.
const fakeArtifact = `
 "exec probe /bin/mkdir -m 700 /private/tmp/atelier-"*) echo "$6" > guest-dir ;;
 "exec -i probe /bin/dd of="*" bs=2097152 seek="*" conv=notrunc")
   test "$5" = "of=$(cat guest-dir)/app.zip"
   cat > chunk
   test "$(wc -c < chunk)" -le 2097152
   test "$7" = "seek=$(cat index 2>/dev/null || echo 0)"
   echo $(($(cat index 2>/dev/null || echo 0)+1)) > index
   if [ -e ../truncate ]; then echo bad > chunk; fi
   cat chunk >> received ;;
 "exec probe /usr/bin/shasum -a 256 "*)
   test "$6" = "$(cat guest-dir)/app.zip"
   if cmp -s received ../../atelier-mac-test/apps/Demo.zip; then
     printf '%s  %s\n' "$(cat ../digest)" "$6"
   else
     echo truncated
   fi ;;
 "exec probe /usr/bin/ditto -x -k "*)
   test "$6" = "$(cat guest-dir)/app.zip"
   test "$7" = "$(cat guest-dir)/unpacked" ;;
 "exec probe /bin/realpath "*"Demo App.app/Contents/Info.plist")
   test "$4" = "$(cat guest-dir)/unpacked/Demo App.app/Contents/Info.plist"
   if [ -e ../redirect ]; then echo /elsewhere; else echo "$4"; fi ;;
 "exec probe /usr/bin/codesign --verify --deep --strict -R="*)
   test "$7" = '-R=anchor apple generic and identifier "com.example.Demo" and certificate leaf[subject.OU] = "12345ABCDE" and certificate 1[field.1.2.840.113635.100.6.2.6] exists and certificate leaf[field.1.2.840.113635.100.6.1.13] exists'
   test "$8" = "$(cat guest-dir)/unpacked/Demo App.app"
   test ! -e ../bad-signature ;;
 "exec probe /usr/bin/plutil -extract "*" raw -o - "*)
   test "$9" = "$(cat guest-dir)/unpacked/Demo App.app/Contents/Info.plist"
   case "$5" in
    CFBundleIdentifier) echo com.example.Demo ;;
    CFBundleShortVersionString) echo 0.3.1 ;;
    CFBundleVersion) if [ -e ../bad-build ]; then echo '405 '; elif [ -e ../expected-build ]; then cat ../expected-build; else echo 405; fi ;;
    *) exit 2 ;;
   esac ;;
 "exec probe /usr/sbin/spctl --assess --type execute -vv "*)
   test "$8" = "$(cat guest-dir)/unpacked/Demo App.app"
   echo 'source=Notarized Developer ID' >&2
   echo sensitive-output
   if [ -e ../stapled-rejected ]; then exit 3; fi
   if [ -e ../assessment-error ]; then exit 1; fi ;;
`

func demo(data string) artifact {
	return artifact{Basename: "Demo.zip", SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(data))), AppName: "Demo App.app", TeamID: "12345ABCDE", BundleID: "com.example.Demo", Version: "0.3.1", Build: "405"}
}

func (h *host) request(a artifact) string {
	raw, _ := json.Marshal(params{HostID: h.id, Artifact: &a})
	return string(raw)
}

func TestArtifactAssessment(t *testing.T) {
	for _, tc := range []struct{ flag, failed, assessment, forbidden string }{
		{"", "", "accepted", ""},
		{"stapled-rejected", "gatekeeper_execute", "rejected", ""},
		{"assessment-error", "gatekeeper_execute", "error", ""},
		{"bad-build", "bundle_identity", "not_tested", "spctl --assess"},
		{"bad-signature", "developer_id_signature", "not_tested", "plutil"},
		{"redirect", "extract_app", "not_tested", "codesign"},
		{"truncate", "guest_sha256", "not_tested", "ditto"},
	} {
		t.Run("guest-"+tc.flag, func(t *testing.T) {
			h, c, _, _ := fixture(t)
			data := strings.Repeat("PK\x00\xff", chunkSize/4) + "tail"
			pin := demo(data)
			write(t, filepath.Join(h.home, "atelier-mac-test/apps", pin.Basename), data)
			write(t, filepath.Join(h.home, ".tart/digest"), pin.SHA256)
			if tc.flag != "" {
				write(t, filepath.Join(h.home, ".tart", tc.flag), "")
			}
			snap := testclient.Wait(t, c, testclient.StartJob(t, c, validate, h.request(pin)))
			var r result
			raw, _ := json.Marshal(snap)
			if json.Unmarshal(snap.Result, &r) != nil || r.DeveloperIDAssessment != tc.assessment || r.Failed != tc.failed || !r.Clean || !absent(h.workspace) || snap.LogLines != 0 || strings.Contains(string(raw), "sensitive-") || strings.Contains(string(raw), "source=Notarized") {
				t.Fatalf("bad evidence %s", raw)
			}
			if tc.failed == "" && snap.State != job.Succeeded || tc.failed != "" && snap.State != job.Failed {
				t.Fatalf("job state %s", raw)
			}
			if (r.VerifiedArtifact != nil) != (tc.assessment != "not_tested") || r.VerifiedArtifact != nil && *r.VerifiedArtifact != pin {
				t.Fatalf("build identity %s", raw)
			}
			trace, err := os.ReadFile(filepath.Join(h.home, ".tart/calls"))
			if err != nil || strings.Count(string(trace), "exec -i probe /bin/dd ") != 2 || tc.forbidden != "" && strings.Contains(string(trace), tc.forbidden) || strings.Count(string(trace), "spctl --assess") > 1 {
				t.Fatalf("unexpected commands %v %s", err, trace)
			}
			checkNoAppInstallOrLaunch(t, string(trace))
		})
	}
}

func TestMalformedArtifact(t *testing.T) {
	h, c, _, _ := fixture(t)
	valid := h.request(demo("data"))
	for _, pair := range [][2]string{
		{"Demo.zip", "../Demo.zip"}, {"Demo.zip", "/tmp/Demo.zip"}, {"Demo.zip", strings.Repeat("x", 125) + ".zip"}, {"Demo.zip", "--opt.zip"},
		{"Demo App.app", "sub/App.app"}, {"Demo App.app", "App.app;exit"}, {"com.example.Demo", `bad\\" or true`},
		{"12345ABCDE", "abc"}, {"0.3.1", "$PATH"}, {"405", strings.Repeat("1", 65)}, {demo("data").SHA256, "f"},
		{`"artifact":{`, `"artifact":{"path":"bad",`}, {`"build":"405"`, `"build":405`}, {`,"build":"405"`, ""},
	} {
		req := strings.Replace(valid, pair[0], pair[1], 1)
		if _, err := testclient.Call(t, c, validate, req); err == nil || err.Data.Code != rpc.CodeBadRequest {
			t.Fatalf("accepted %s: %v", req, err)
		}
	}
	if !absent(h.workspace) || !absent(filepath.Join(h.home, ".tart/calls")) {
		t.Fatal("malformed request reached Tart")
	}
}

func TestUnsafeArtifact(t *testing.T) {
	for _, bad := range []string{"wrong hash", "missing", "oversize", "hardlink", "zip", "apps", "atelier-mac-test"} {
		t.Run(bad, func(t *testing.T) {
			h, c, _, _ := fixture(t)
			pin := demo("data")
			path := filepath.Join(h.home, "atelier-mac-test/apps", pin.Basename)
			write(t, path, "data")
			switch bad {
			case "wrong hash":
				write(t, path, "other")
			case "missing":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			case "oversize":
				if err := os.Truncate(path, maxZIP+1); err != nil {
					t.Fatal(err)
				}
			case "hardlink":
				if err := os.Link(path, path+".link"); err != nil {
					t.Fatal(err)
				}
			default:
				if bad != "zip" {
					path = filepath.Dir(path)
				}
				if bad == "atelier-mac-test" {
					path = filepath.Dir(path)
				}
				if err := os.Rename(path, path+".real"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(path+".real", path); err != nil {
					t.Fatal(err)
				}
			}
			snap := testclient.Wait(t, c, testclient.StartJob(t, c, validate, h.request(pin)))
			var r result
			if snap.State != job.Failed || json.Unmarshal(snap.Result, &r) != nil || !r.Clean || r.Failed != "artifact_sha256" || !absent(h.workspace) || !absent(filepath.Join(h.home, ".tart/calls")) {
				t.Fatalf("unsafe artifact %s %s", snap.State, snap.Result)
			}
		})
	}
}
