package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveLocalPath(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"inbox", "outbox/sub"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	linkDir := filepath.Join(root, "inbox", "linkdir")
	if err := os.Symlink(filepath.Join(root, "outbox", "sub"), linkDir); err != nil {
		t.Fatal(err)
	}

	t.Run("ordinary parent traversal", func(t *testing.T) {
		t.Chdir(filepath.Join(root, "inbox"))
		got, err := resolveLocalPath("../outbox/file")
		if err != nil {
			t.Fatal(err)
		}
		if want := filepath.Join(root, "outbox", "file"); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("symlinked cwd resolves physically", func(t *testing.T) {
		t.Chdir(linkDir)
		t.Setenv("PWD", linkDir)
		got, err := resolveLocalPath("../file")
		if err != nil {
			t.Fatal(err)
		}
		if want := filepath.Join(root, "outbox", "file"); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("refuses symlink or missing directory before dotdot", func(t *testing.T) {
		t.Chdir(filepath.Join(root, "inbox"))
		for _, raw := range []string{
			"linkdir/../file",
			"missing/../file",
			linkDir + "/../file",
		} {
			if got, err := resolveLocalPath(raw); err == nil {
				t.Fatalf("resolveLocalPath(%q) = %q, want error", raw, got)
			}
		}
	})
}
