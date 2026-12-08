package socket

import "testing"

func TestDefaultPath(t *testing.T) {
	t.Setenv(Env, "/tmp/x/a.sock")
	path, err := DefaultPath()
	if err != nil || path != "/tmp/x/a.sock" {
		t.Fatalf("DefaultPath() = %q, %v", path, err)
	}
}
