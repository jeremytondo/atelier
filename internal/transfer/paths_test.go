package transfer

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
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
	if _, err := approve(home, path, false, false, true); err == nil {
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
		if err := s.publish(); err == nil {
			t.Fatal("accepted late destination")
		}
		s.cleanup()
		if b, err := os.ReadFile(path); err != nil || string(b) != "raced" {
			t.Fatal("lost concurrent write")
		}
	}
}

func TestRejectInvalidStream(t *testing.T) {
	for _, name := range []string{"..", "../../outside", "/absolute", "a/../b", ".", "file\x00name", "truncated"} {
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
		stream.WriteString("ab")
		if err := s.receive(&counter{Reader: &stream, update: func(int64) error { return nil }}, true); err == nil {
			t.Fatalf("accepted %q", name)
		}
		s.cleanup()
		if entries, err := os.ReadDir(home + "/inbox"); err != nil || len(entries) > 0 {
			t.Fatalf("left staged or escaped file for %q", name)
		}
	}
}
