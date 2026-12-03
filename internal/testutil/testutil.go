// Package testutil holds helpers shared by tests. Only tests import it.
package testutil

import (
	"os"
	"testing"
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
