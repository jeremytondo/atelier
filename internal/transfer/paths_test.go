package transfer

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func receiver(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	for _, name := range []string{".config/atelier", "inbox"} {
		if err := os.MkdirAll(filepath.Join(home, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(home+"/.config/atelier/transfers.json", []byte(`{"write":["~/inbox"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	return home
}

func TestPathsFailClosed(t *testing.T) {
	home := receiver(t)
	path := home + "/inbox/file"
	if err := os.WriteFile(home+"/private", []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(home+"/private", path); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{path, "~/inbox/../private", "~/inbox", "~/inbox/.atelier-transfer-hidden", "~/inbox-other/name", "/etc/name", "~/inbox/./other"} {
		if _, err := approve(home, name, true, true, true); err == nil {
			t.Fatalf("approved %s", name)
		}
	}
	ordinary := home + "/inbox/ordinary"
	if err := os.WriteFile(ordinary, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := approve(home, ordinary, false, false, true); err == nil {
		t.Fatal("read without approval")
	}
	policy := home + "/.config/atelier/transfers.json"
	for _, bad := range []string{`{"write":["~/inbox"],"write":["~/inbox"]}`, `{"write":["~/inbox"],"extra":true}`, `{"write":["~/inbox","~/../bad"]}`} {
		if err := os.WriteFile(policy, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := approve(home, "~/inbox/new", true, false, false); err == nil {
			t.Fatalf("allowed %s", bad)
		}
	}
}

func TestLateDestination(t *testing.T) {
	for _, replace := range []bool{false, true} {
		home := receiver(t)
		path := home + "/inbox/file"
		if replace {
			if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		target, err := approve(home, path, true, replace, false)
		if err != nil {
			t.Fatal(err)
		}
		defer target.parent.Close()
		s, err := target.stage()
		if err != nil {
			t.Fatal(err)
		}
		if err := s.write(bytes.NewBufferString("incoming"), resultName, 8); err != nil {
			t.Fatal(err)
		}
		if replace {
			if err := os.Rename(path, path+".old"); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(path, []byte("raced"), 0600); err != nil {
			t.Fatal(err)
		}
		_, seal, err := walk(t.Context(), s.dir, resultName, nil, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.publish(t.Context(), seal); err == nil {
			t.Fatal("accepted late destination")
		}
		s.cleanup()
		if b, err := os.ReadFile(path); err != nil || string(b) != "raced" {
			t.Fatal("lost concurrent write")
		}
	}
}

func TestRejectInvalidStream(t *testing.T) {
	for _, name := range []string{"..", "../../outside", "/absolute", "a/../b", ".", "file\x00name"} {
		checkRejectedStream(t, name, []byte("abcde"), denied)
	}
}

func TestTruncatedStream(t *testing.T) {
	checkRejectedStream(t, "regular", []byte("ab"), interrupted)
}

func checkRejectedStream(t *testing.T, name string, payload []byte, want failure) {
	t.Helper()
	home := receiver(t)
	target, err := approve(home, "~/inbox/tree", true, false, true)
	if err != nil {
		t.Fatal(err)
	}
	defer target.parent.Close()
	s, err := target.stage()
	if err != nil {
		t.Fatal(err)
	}
	var stream bytes.Buffer
	binary.Write(&stream, binary.BigEndian, header{1, -1})
	stream.WriteString(".")
	binary.Write(&stream, binary.BigEndian, header{uint16(len(name)), 5})
	stream.WriteString(name)
	stream.Write(payload)
	if len(payload) == 5 {
		binary.Write(&stream, binary.BigEndian, header{})
	}
	if err := s.receive(&counter{Reader: &stream, update: func(int64) error { return nil }}, true); err != want {
		t.Fatalf("received %q: %v, want %v", name, err, want)
	}
	s.cleanup()
	if entries, err := os.ReadDir(home + "/inbox"); err != nil || len(entries) > 0 {
		t.Fatalf("left staged or escaped file for %q", name)
	}
}

func TestHomeAlias(t *testing.T) {
	home := receiver(t)
	physical, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(home, alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(home+"/inbox", home+"/inbox/alias"); err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{"~", alias, physical} {
		target, err := approve(alias, prefix+"/inbox/file", true, false, false)
		if err != nil {
			t.Fatal(err)
		}
		target.parent.Close()
		if _, err := approve(alias, prefix+"/inbox/alias/file", true, false, false); err != denied {
			t.Fatalf("accepted nested alias via %q", prefix)
		}
	}
}

func TestRollbackSecondWriter(t *testing.T) {
	for _, when := range []string{"before", "during"} {
		t.Run(when, func(t *testing.T) {
			home := receiver(t)
			path := home + "/inbox/file"
			if err := os.WriteFile(path, []byte("first"), 0600); err != nil {
				t.Fatal(err)
			}
			target, err := approve(home, path, true, true, false)
			if err != nil {
				t.Fatal(err)
			}
			defer target.parent.Close()
			s, err := target.stage()
			if err != nil {
				t.Fatal(err)
			}
			if err := s.write(bytes.NewBufferString("incoming"), resultName, 8); err != nil {
				t.Fatal(err)
			}
			f, err := openEntry(s.dir, resultName)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			info, err := f.Stat()
			if err != nil {
				t.Fatal(err)
			}
			// Simulate an unexpected first writer entering just before publication.
			if err := os.Rename(path, path+".old"); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("raced"), 0600); err != nil {
				t.Fatal(err)
			}
			swap := func() error { return promote(int(s.dir.Fd()), int(s.parent.Fd()), s.name, true) }
			if err := swap(); err != nil {
				t.Fatal(err)
			}
			replace := func() {
				if err := os.Rename(path, path+".moved"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("second"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if when == "before" {
				replace()
			}
			if err := s.rollback(info, func() error {
				if when == "before" {
					t.Fatal("exchanged unrelated destination")
				}
				replace()
				return swap()
			}); err != uncertain {
				t.Fatalf("rollback: %v", err)
			}
			s.cleanup()
			other := filepath.Join(home, "inbox", s.temp, resultName)
			if when == "during" {
				path, other = other, path
			}
			for name, want := range map[string]string{path: "second", other: "raced"} {
				if b, err := os.ReadFile(name); err != nil || string(b) != want {
					t.Fatalf("lost %s writer: %q %v", want, b, err)
				}
			}
		})
	}
}

func TestCleanupLargeTree(t *testing.T) {
	home := receiver(t)
	target, err := approve(home, "~/inbox/tree", true, false, true)
	if err != nil {
		t.Fatal(err)
	}
	defer target.parent.Close()
	s, err := target.stage()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.write(nil, resultName, -1); err != nil {
		t.Fatal(err)
	}
	for i := range 375 {
		if err := s.write(bytes.NewReader(nil), fmt.Sprintf("%s/%d", resultName, i), 0); err != nil {
			t.Fatal(err)
		}
	}
	s.cleanup()
	if entries, err := os.ReadDir(home + "/inbox"); err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
}

// The first cancellation check in the final walk marks the point after
// endpoint approval but before the staged tree has been scanned.
type scanContext struct {
	context.Context
	onVisit func()
}

func (c *scanContext) Err() error {
	c.onVisit()
	return c.Context.Err()
}

func TestApprovalDuringFinalScan(t *testing.T) {
	for _, change := range []string{"relocate", "revoke", "cancel"} {
		t.Run(change, func(t *testing.T) {
			home := receiver(t)
			parent := home + "/inbox"
			dst, err := approve(home, "~/inbox/file", true, false, false)
			if err != nil {
				t.Fatal(err)
			}
			defer dst.parent.Close()
			s, err := dst.stage()
			if err != nil {
				t.Fatal(err)
			}
			if err := s.write(bytes.NewBufferString("data"), resultName, 4); err != nil {
				t.Fatal(err)
			}
			_, seal, err := walk(t.Context(), s.dir, resultName, nil, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			if err := dst.recheck(); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			dirs := []string{parent}
			want := denied
			scan := &scanContext{Context: ctx, onVisit: sync.OnceFunc(func() {
				switch change {
				case "relocate":
					moved := home + "/outside"
					if err := os.Rename(parent, moved); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(parent, 0700); err != nil {
						t.Fatal(err)
					}
					dirs = append(dirs, moved)
				case "revoke":
					if err := os.Remove(home + "/.config/atelier/transfers.json"); err != nil {
						t.Fatal(err)
					}
				case "cancel":
					cancel()
					want = interrupted
				}
			})}
			err = s.publish(scan, seal)
			s.cleanup()
			if err != want {
				t.Fatalf("publish returned %v, want %v", err, want)
			}
			for _, dir := range dirs {
				if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
					t.Fatalf("unexpected contents in %s: %v %v", dir, entries, err)
				}
			}
		})
	}
}

func TestPreserveOverwriteOnSyncFailure(t *testing.T) {
	home := receiver(t)
	path := home + "/inbox/file"
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	dst, err := approve(home, path, true, true, false)
	if err != nil {
		t.Fatal(err)
	}
	s, err := dst.stage()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.write(bytes.NewBufferString("new"), resultName, 3); err != nil {
		t.Fatal(err)
	}
	if err := promote(int(s.dir.Fd()), int(dst.parent.Fd()), dst.name, true); err != nil {
		t.Fatal(err)
	}
	// Force Sync to fail while cleanup still has the staging descriptor.
	dst.parent.Close()
	if err := s.sync(); err != uncertain {
		t.Fatalf("sync returned %v", err)
	}
	s.cleanup()
	for name, want := range map[string]string{path: "new", filepath.Join(home, "inbox", s.temp, resultName): "old"} {
		if b, err := os.ReadFile(name); err != nil || string(b) != want {
			t.Fatalf("lost %s file: %q %v", want, b, err)
		}
	}
}
