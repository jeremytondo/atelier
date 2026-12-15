// Package testutil holds helpers shared by tests. Only tests import it.
package testutil

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

// SymlinkHome mirrors systems where /home points to /var/home.
func SymlinkHome(t testing.TB) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "var/home/alice"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("var/home", filepath.Join(root, "home")); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(root, "home/alice")
}

// SocketDir is a temporary directory short enough for socket paths, which
// macOS limits to 104 bytes. It's under /tmp only if the usual one is too
// long and /tmp is usable.
func SocketDir(t testing.TB) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "at")
	if err != nil {
		t.Fatal(err)
	}
	if len(dir) > 80 {
		if short, err := os.MkdirTemp("/tmp", "at"); err == nil {
			os.Remove(dir)
			dir = short
		}
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// WaitFor waits up to timeout for cond to hold, checking every few
// milliseconds, and fails the test if it never does.
func WaitFor(t testing.TB, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("still waiting after %s", timeout)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// SameJSON fails the test unless got and want are the same JSON value,
// whatever their formatting or key order.
func SameJSON(t testing.TB, what string, got json.RawMessage, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("%s: %v in %s", what, err, got)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("want: %v", err)
	}
	if diff := cmp.Diff(w, g); diff != "" {
		t.Errorf("%s (-want +got):\n%s\ngot %s", what, diff, got)
	}
}
