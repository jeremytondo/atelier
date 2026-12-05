// Package testutil holds helpers shared by tests. Only tests import it.
package testutil

import (
	"os"
	"testing"
	"time"
)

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
