package mactest

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
)

// Use the production profile builder, replacing only sandbox-exec itself.
// Exec the fake Tart in place so cancellation tests exercise the same PID.
func fakeSandbox(t *testing.T, h *host) {
	t.Helper()
	root := filepath.Join(h.home, "user folders")
	for _, name := range []string{"T", "C"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(root, "sandbox-exec")
	write(t, bin, `#!/bin/sh
set -eu
test "$#" = 17
case "$*" in *sensitive-*|*private-account*|*TART_REGISTRY*) exit 8;; esac
test "$1" = -D
test "$2" = "STAGE=$(pwd -P)"
test "$4" = "NSIRD_PREFIX=$(cd ../../'user folders/T' && pwd -P)/TemporaryItems/NSIRD_tart_"
test "$6" = "TART_USER_CACHE=$(cd ../../'user folders/C' && pwd -P)/com.github.cirruslabs.tart"
library=$(cd ../.. && pwd -P)/Library
test "$8" = "TART_LIB_CACHE=$library/Caches/com.github.cirruslabs.tart"
test "${10}" = "TART_HTTPSTORAGE=$library/HTTPStorages/com.github.cirruslabs.tart"
test "${12}" = "TART_COOKIES=$library/HTTPStorages/com.github.cirruslabs.tart.binarycookies"
test "${13}" = -p
case "${14}" in *'(deny file-write*)'*'(deny file-read* file-write*'*'Cache\.db'*) ;; *) exit 9;; esac
shift 14
test "$2" = pull
test "$3" = "$(cat ../image)"
echo pull >> ../sandbox-calls
if test -e ../sandbox-denied; then echo "$TART_REGISTRY_PASSWORD" >&2; exit 1; fi
exec "$@"
`)
	if err := os.Chmod(bin, 0700); err != nil {
		t.Fatal(err)
	}
	h.sandbox = func(_ context.Context, stage string) []string {
		args := sandboxArgs(stage, filepath.Join(root, "T"), filepath.Join(root, "C"), h.home)
		if len(args) == 0 || args[0] != "/usr/bin/sandbox-exec" {
			return nil
		}
		args[0] = bin
		return args
	}
}

func TestPullRequiresSandbox(t *testing.T) {
	for _, mode := range []string{"missing", "invalid-path", "denied"} {
		t.Run(mode, func(t *testing.T) {
			f := pullFixture(t)
			want := "pull_confinement"
			switch mode {
			case "missing":
				f.sandbox = nil
			case "invalid-path":
				if err := os.Symlink(f.home, filepath.Join(f.home, "user folders/T/TemporaryItems")); err != nil {
					t.Fatal(err)
				}
			case "denied":
				write(t, filepath.Join(f.root, "sandbox-denied"), "")
				want = "pull_digest"
			}
			snap, r := f.wait(t, testclient.StartJob(t, f.c, pull, f.request))
			calls, _ := os.ReadFile(filepath.Join(f.root, "sandbox-calls"))
			if snap.State != job.Failed || !r.Clean || r.Failed != want || !absent(filepath.Join(f.root, "calls")) || !absent(f.stage) {
				t.Fatal(string(snap.Result))
			}
			if mode == "denied" {
				if string(calls) != "pull\n" {
					t.Fatal("expected one confined attempt")
				}
			} else if len(calls) != 0 || !absent(filepath.Join(f.root, "gh-calls")) {
				t.Fatal("read login or ran pull without confinement")
			}
		})
	}
}
