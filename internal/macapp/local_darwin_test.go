package macapp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/jeremytondo/atelier/internal/rpc"
)

// Only sign disposable copies, ad hoc. No identity or keychain is needed.
func signedTool(t *testing.T, src, id string) string {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "fixture")
	if err := os.WriteFile(path, data, 0700); err != nil {
		t.Fatal(err)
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
	rule := `identifier "com.elevenideas.Atelier.cli"`
	v.rule.Store(&rule)
	return v
}

func TestDarwinHelperCodesign(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path := signedTool(t, "/bin/echo", "com.elevenideas.Atelier.cli")
	v := fixtureVerifier()
	// A transient failure cannot authorize a launch or prevent a later one.
	expired, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	if err := v.check(expired, path); err == nil || rpc.AsError(err).Data.Code != rpc.CodeTimeout {
		t.Fatalf("expired check: %v", err)
	}
	var sawPID bool
	out, err := verifiedOutput(t.Context(), []string{path, "verified"}, func(ctx context.Context, object string) error {
		if object != path {
			sawPID = true
			if _, err := strconv.Atoi(object); err != nil {
				return err
			}
			info, err := systemCodesign(ctx, "-dv", object)
			if err != nil || !strings.Contains(string(info), "Identifier=com.elevenideas.Atelier.cli") {
				t.Errorf("display suspended PID: %v: %s", err, info)
			}
			if err := v.sign.verify(ctx, object, requirement("cli", "ABC1234567")); err == nil {
				t.Error("ad hoc code passed the real Developer ID requirement")
			}
		}
		return v.check(ctx, object)
	})
	if err != nil || !sawPID || string(out) != "verified\n" {
		t.Fatalf("verified launch: %q, pid check %t, %v", out, sawPID, err)
	}
}

func TestDarwinRefuseHelperReplacement(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, fixture := range []string{"unsigned", "wrong identifier"} {
		t.Run(fixture, func(t *testing.T) {
			path := signedTool(t, "/usr/bin/touch", "com.elevenideas.Atelier.cli")
			marker := filepath.Join(t.TempDir(), "ran")
			replacement := filepath.Join(t.TempDir(), "replacement")
			if fixture == "unsigned" {
				if err := os.WriteFile(replacement, []byte("#!/bin/sh\n: > \"$1\"\n"), 0700); err != nil {
					t.Fatal(err)
				}
			} else {
				replacement = signedTool(t, "/usr/bin/touch", "test.untrusted")
			}
			v := fixtureVerifier()
			swapped, checkedPID := false, false
			_, err := verifiedOutput(t.Context(), []string{path, marker}, func(ctx context.Context, object string) error {
				if object != path {
					checkedPID = true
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
