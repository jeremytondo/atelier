package socket

import "testing"

func TestDefaultPaths(t *testing.T) {
	t.Setenv(Env, "/tmp/x/a.sock")
	t.Setenv(ServeEnv, "")
	path, err := DefaultPath()
	if err != nil || path != "/tmp/x/a.sock" {
		t.Fatalf("DefaultPath() = %q, %v", path, err)
	}
	if serve, _ := DefaultServePath(path); serve != "/tmp/x/serve.sock" {
		t.Errorf("DefaultServePath() = %q, want it next to server.sock", serve)
	}
	t.Setenv(ServeEnv, "/tmp/y/b.sock")
	if serve, _ := DefaultServePath(path); serve != "/tmp/y/b.sock" {
		t.Errorf("DefaultServePath() = %q, want the override", serve)
	}
}
