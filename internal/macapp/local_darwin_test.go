package macapp

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/jeremytondo/atelier/internal/rpc"
)

const fixtureID = "com.elevenideas.Atelier.cli"

// Build a native executable as InstalledBuildTests does. On macOS 15 the
// re-signed system tool passed the file check but codesign couldn't find
// the suspended process. Use only disposable ad hoc signatures.
func signedTool(t *testing.T, id string) string {
	t.Helper()
	const source = `
#include <stdio.h>
#include <signal.h>
int main(int argc, char **argv) {
    if (argc != 2) return 1;
    sigset_t mask;
    struct sigaction action;
    if (sigprocmask(SIG_BLOCK, NULL, &mask) || sigismember(&mask, SIGTERM)) return 3;
    if (sigaction(SIGPIPE, NULL, &action) || action.sa_handler != SIG_DFL) return 4;
    FILE *marker = fopen(argv[1], "w");
    if (!marker || fclose(marker)) return 2;
    puts("verified");
    return 0;
}
`
	path := filepath.Join(t.TempDir(), "fixture")
	cc := exec.CommandContext(t.Context(), "/usr/bin/cc", "-x", "c", "-", "-o", path)
	cc.Stdin = strings.NewReader(source)
	if out, err := cc.CombinedOutput(); err != nil {
		t.Fatalf("compile fixture: %v: %s", err, out)
	}
	if out, err := systemCodesign(t.Context(), "--force", "--sign", "-", "--timestamp=none", "--identifier", id, path); err != nil {
		t.Fatalf("ad hoc signing: %v: %s", err, out)
	}
	return path
}

// Only this fixture allows ad hoc code. Production always requires a
// Developer ID Application certificate, even for the right identifier.
func fixtureVerifier() *verifier {
	v := &verifier{sign: systemCodesign}
	rule := `identifier "` + fixtureID + `"`
	v.rule.Store(&rule)
	return v
}

// Log kernel state while the launcher still owns the child. Return to the
// launcher on all errors so it can always reap the child.
func inspectChild(t *testing.T, ctx context.Context, object, wantID string) {
	t.Helper()
	pid, err := strconv.Atoi(object)
	if err != nil || pid <= 0 {
		t.Errorf("expected child PID, got %q", object)
		return
	}
	proc, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(proc.Proc.P_pid) != pid {
		t.Errorf("cannot find suspended PID %d in process table: %v", pid, err)
	} else {
		p := proc.Proc
		const stopped = 4 // SSTOP in Darwin sys/proc.h
		if p.P_stat != stopped {
			t.Errorf("expected suspended child %d, got state %d", pid, p.P_stat)
		}
		t.Logf("child pid=%d comm=%s state=%d exit_status=%#x", pid, unix.ByteSliceToString(p.P_comm[:]), p.P_stat, p.P_xstat)
	}
	if wantID != "" {
		info, err := systemCodesign(ctx, "-dv", object)
		if err != nil || !strings.Contains(string(info), "Identifier="+wantID+"\n") {
			t.Errorf("display suspended PID %d, want %s: %v: %s", pid, wantID, err, info)
		}
	}
}

// Use the same path, arguments, verifier and marker as the swap test. A
// child that cannot start or write its marker must never count as a refusal.
func requireLaunch(t *testing.T, v *verifier, path, marker string) {
	t.Helper()
	var sawPID bool
	out, err := verifiedOutput(t.Context(), []string{path, marker}, func(ctx context.Context, object string) error {
		if object != path {
			sawPID = true
			inspectChild(t, ctx, object, fixtureID)
			if err := v.sign.verify(ctx, object, requirement("cli", "ABC1234567")); err == nil {
				t.Error("ad hoc code passed the real Developer ID requirement")
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("fixture ran before verification or marker inaccessible: %v", err)
			}
		}
		return v.check(ctx, object)
	})
	if err != nil || !sawPID || string(out) != "verified\n" {
		t.Fatalf("verified launch: %q, pid check %t, %v", out, sawPID, err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatalf("expected marker after verified launch: %v", err)
	}
}

func TestDarwinHelperCodesign(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path := signedTool(t, fixtureID)
	v := fixtureVerifier()
	// A transient failure cannot authorize a launch or prevent a later one.
	expired, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	if err := v.check(expired, path); err == nil || rpc.AsError(err).Data.Code != rpc.CodeTimeout {
		t.Fatalf("expired check: %v", err)
	}
	requireLaunch(t, v, path, filepath.Join(t.TempDir(), "ran"))
}

func TestDarwinRefuseHelperReplacement(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, fixture := range []string{"unsigned", "wrong identifier"} {
		t.Run(fixture, func(t *testing.T) {
			path := signedTool(t, fixtureID)
			marker := filepath.Join(t.TempDir(), "ran")
			v := fixtureVerifier()
			requireLaunch(t, v, path, marker)

			var replacementID string
			replacement := filepath.Join(t.TempDir(), "replacement")
			if fixture == "unsigned" {
				if err := os.WriteFile(replacement, []byte("#!/bin/sh\n: > \"$1\"\n"), 0700); err != nil {
					t.Fatal(err)
				}
			} else {
				replacementID = "test.untrusted"
				replacement = signedTool(t, replacementID)
			}
			swapped, checkedPID := false, false
			_, err := verifiedOutput(t.Context(), []string{path, marker}, func(ctx context.Context, object string) error {
				if object != path {
					checkedPID = true
					inspectChild(t, ctx, object, replacementID)
					return v.check(ctx, object)
				}
				if err := v.check(ctx, object); err != nil {
					return err
				}
				// Replace a file that just passed, before posix_spawn opens it.
				if err := os.Rename(replacement, path); err != nil {
					return err
				}
				swapped = true
				return nil
			})
			if !swapped || !checkedPID || err == nil || rpc.AsError(err).Data.Code != rpc.CodeRefused {
				t.Fatalf("swap %t, checked PID %t, refusal %v", swapped, checkedPID, err)
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("replacement ran or marker inaccessible: %v", err)
			}
			if err := v.check(t.Context(), path); err == nil {
				t.Fatal("accepted the replacement on disk")
			}
		})
	}
}

// Keeping our copy of the write end open simulates a descendant inheriting
// stdout. The helper itself has exited successfully.
func TestHelperOutputWithInheritedPipe(t *testing.T) {
	for _, reply := range []string{`{"ok":true}`, `{"ok":`} {
		t.Run(reply, func(t *testing.T) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			defer w.Close()
			child, err := os.StartProcess("/bin/echo", []string{"echo", reply}, &os.ProcAttr{
				Files: []*os.File{nil, w, nil},
			})
			if err != nil {
				t.Fatal(err)
			}
			out, err := waitForOutput(child, r, 100*time.Millisecond)
			if string(out) != reply+"\n" || (err == nil) != (reply == `{"ok":true}`) {
				t.Fatalf("reply %q, err %v", out, err)
			}
		})
	}
}
