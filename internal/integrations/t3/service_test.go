package t3_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jeremytondo/atelier/internal/integrations/t3"
)

func TestParseServiceStatus(t *testing.T) {
	for name, tt := range map[string]struct {
		out  string
		want t3.ServiceStatus
	}{
		"installed": {
			out:  "T3 Code service\nStatus: installed · t3@0.1.14-nightly.20261203.5664\nLogs: ~/.t3/userdata/logs\n",
			want: t3.ServiceStatus{Verdict: t3.ServiceInstalled, Version: "0.1.14-nightly.20261203.5664", Line: "Status: installed · t3@0.1.14-nightly.20261203.5664"},
		},
		"not installed": {
			out: "Status: not installed\nNext: Run `t3 service install` to install it.\n",
			// Next is read whatever it says; only a repair runs it, checked.
			want: t3.ServiceStatus{Verdict: t3.ServiceNotInstalled, Line: "Status: not installed", Next: "t3"},
		},
		"needs repair": {
			out: "Status: needs an update or repair\nNext: Run `/home/me/.t3/runtime/versions/0.1.14/t3 service install` to repair it.\n",
			want: t3.ServiceStatus{
				Verdict: t3.ServiceNeedsRepair, Line: "Status: needs an update or repair",
				Next: "/home/me/.t3/runtime/versions/0.1.14/t3",
			},
		},
		"something else": {
			out:  "Status: on fire\n",
			want: t3.ServiceStatus{Verdict: t3.ServiceUnknown, Line: "Status: on fire"},
		},
		"nothing": {out: "error: no such command\n", want: t3.ServiceStatus{Verdict: t3.ServiceUnknown}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := t3.ParseServiceStatus(tt.out); got != tt.want {
				t.Errorf("ParseServiceStatus = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// script writes an executable shell script at path.
func script(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadServiceStatus(t *testing.T) {
	home := t.TempDir()
	launcher := t3.Launcher(home)
	if _, err := t3.ReadServiceStatus(context.Background(), launcher); !errors.Is(err, t3.ErrNotInstalled) {
		t.Errorf("without a launcher: %v, want ErrNotInstalled", err)
	}
	// T3 exits non-zero for a service that needs repair; what it says
	// still counts.
	script(t, launcher, "echo 'Status: needs an update or repair'\necho 'Next: Run `/x/t3 service install` to repair it.'\nexit 1")
	st, err := t3.ReadServiceStatus(context.Background(), launcher)
	if err != nil || st.Verdict != t3.ServiceNeedsRepair || st.Next != "/x/t3" {
		t.Errorf("ReadServiceStatus = %+v, %v", st, err)
	}
	script(t, launcher, "echo 'segfault' >&2; exit 3")
	if _, err := t3.ReadServiceStatus(context.Background(), launcher); err == nil || !strings.Contains(err.Error(), "segfault") {
		t.Errorf("a t3 that says nothing: %v", err)
	}
}

// tempDir is a temporary directory with its symlinks resolved, as
// RepairBinary returns paths: on macOS, /var is /private/var.
func tempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRepairBinary(t *testing.T) {
	home := tempDir(t)
	t3Home := filepath.Join(home, ".t3")
	versions := filepath.Join(t3Home, "runtime", "versions")
	build := script(t, filepath.Join(versions, "0.1.14", "t3"), "")
	elsewhere := script(t, filepath.Join(home, "evil", "t3"), "")
	deep := script(t, filepath.Join(versions, "0.1.14", "bin", "t3"), "")
	notExec := filepath.Join(versions, "0.1.13", "t3")
	if err := os.MkdirAll(filepath.Dir(notExec), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(notExec, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	// The build T3 names, in runtime/versions, runs.
	if path, ignored, err := t3.RepairBinary(t3Home, home, build); path != build || ignored != "" || err != nil {
		t.Errorf("RepairBinary(%s) = %q %q %v", build, path, ignored, err)
	}
	// Anything else it names never does: without the launcher, nothing
	// runs at all.
	missing := filepath.Join(versions, "0.1.99", "t3")
	for _, next := range []string{elsewhere, deep, notExec, missing, filepath.Join(versions, "0.1.14", "..", "..", "..", "..", "evil", "t3"), "t3", "relative/runtime/versions/0.1.14/t3"} {
		path, ignored, err := t3.RepairBinary(t3Home, home, next)
		if path != "" || ignored == "" || !errors.Is(err, t3.ErrNotInstalled) {
			t.Errorf("RepairBinary(%s) without a launcher = %q %q %v, want nothing to run", next, path, ignored, err)
		}
	}
	// With the launcher, it runs instead, as the dotfiles' hook falls back.
	launcher := script(t, t3.Launcher(home), "")
	for _, next := range []string{elsewhere, deep, notExec, ""} {
		path, ignored, err := t3.RepairBinary(t3Home, home, next)
		if path != launcher || err != nil || (next != "") != (ignored != "") {
			t.Errorf("RepairBinary(%q) = %q %q %v, want the launcher", next, path, ignored, err)
		}
	}
	// Without runtime/versions, even the build's path isn't run.
	if path, ignored, err := t3.RepairBinary(filepath.Join(home, "nowhere"), home, build); path != launcher || ignored == "" || err != nil {
		t.Errorf("RepairBinary without runtime/versions = %q %q %v, want the launcher", path, ignored, err)
	}
}

// TestRepairBinarySymlinks compares the build T3 names with
// runtime/versions as their symlinks resolve: a home reached through a link
// still matches, and a t3 that links out of runtime/versions doesn't.
func TestRepairBinarySymlinks(t *testing.T) {
	root := tempDir(t)
	// /home links to /var/home, as on Fedora Atomic.
	real := filepath.Join(root, "var", "home", "me")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "var", "home"), filepath.Join(root, "home")); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(root, "home", "me")
	build := script(t, filepath.Join(real, ".t3", "runtime", "versions", "0.1.15", "t3"), "")

	// Atelier knows the home by one path, T3 names the build by the other,
	// either way round.
	for _, tt := range []struct{ home, next string }{
		{linked, build},
		{real, filepath.Join(linked, ".t3", "runtime", "versions", "0.1.15", "t3")},
	} {
		path, ignored, err := t3.RepairBinary(filepath.Join(tt.home, ".t3"), tt.home, tt.next)
		if path != build || ignored != "" || err != nil {
			t.Errorf("RepairBinary(home %s, %s) = %q %q %v, want %s", tt.home, tt.next, path, ignored, err, build)
		}
	}

	// A t3 in runtime/versions that links elsewhere isn't run: the launcher
	// is.
	evil := script(t, filepath.Join(real, "evil", "t3"), "")
	escape := filepath.Join(real, ".t3", "runtime", "versions", "0.1.16", "t3")
	if err := os.MkdirAll(filepath.Dir(escape), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(evil, escape); err != nil {
		t.Fatal(err)
	}
	launcher := script(t, t3.Launcher(real), "")
	path, ignored, err := t3.RepairBinary(filepath.Join(linked, ".t3"), real, escape)
	if path != launcher || ignored == "" || err != nil {
		t.Errorf("RepairBinary(%s, linking to %s) = %q %q %v, want the launcher", escape, evil, path, ignored, err)
	}
}
