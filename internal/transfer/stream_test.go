package transfer

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"
)

func TestProgressNeedsBytes(t *testing.T) {
	for _, r := range []io.Reader{bytes.NewReader(nil), bytes.NewReader([]byte{1}), &bulkConn{check: func() error { return identity }}} {
		c := counter{Reader: r, update: func(n int64) error { t.Fatalf("reported %d bytes", n); return nil }}
		if n, _ := c.Read(nil); n != 0 {
			t.Fatal(n)
		}
	}
}

func TestProgressExcludesFraming(t *testing.T) {
	target, err := approve(receiver(t), "~/inbox/file", true, false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer target.parent.Close()
	s, err := target.stage()
	if err != nil {
		t.Fatal(err)
	}
	defer s.cleanup()
	var stream bytes.Buffer
	binary.Write(&stream, binary.BigEndian, header{1, 4})
	stream.WriteString(".data")
	binary.Write(&stream, binary.BigEndian, header{})
	progress := &counter{Reader: &stream, update: func(n int64) error {
		if n != 4 {
			t.Fatalf("reported %d bytes", n)
		}
		return nil
	}}
	if err := s.receive(progress, false); err != nil || progress.total != 4 {
		t.Fatalf("received %d bytes, %v", progress.total, err)
	}
}

func TestRecheckDuringStream(t *testing.T) {
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if err := os.WriteFile(dir.Name()+"/file", []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	// Expire a successful check and revoke access. The refusal should
	// take precedence over any error from the underlying connection.
	local, remote := net.Pipe()
	defer local.Close()
	remote.Close()
	for _, reason := range []failure{identity, denied} {
		var access error
		c := &bulkConn{Conn: local, check: func() error { return access }}
		if err := c.guard(); err != nil {
			t.Fatal(err)
		}
		access = reason
		c.checked = c.checked.Add(-11 * time.Second)
		if _, _, err := walk(t.Context(), dir, "file", nil, c); err != reason {
			t.Fatalf("send: %v", err)
		}
		var prefix bytes.Buffer
		binary.Write(&prefix, binary.BigEndian, header{1, 4})
		prefix.WriteString(".ab")
		s := stage{dir: dir, target: &target{}}
		progress := counter{Reader: io.MultiReader(&prefix, c), update: func(int64) error { return nil }}
		if err := s.receive(&progress, false); err != reason || progress.total != 2 {
			t.Fatalf("receive: %v after %d bytes", err, progress.total)
		}
		if err := os.Remove(dir.Name() + "/" + resultName); err != nil {
			t.Fatal(err)
		}
	}
}

type mutatingWire struct {
	mutate func()
}

func (w mutatingWire) Write(p []byte) (int, error) {
	w.mutate()
	return len(p), nil
}

func TestSourceChangedDuringCopy(t *testing.T) {
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	path := dir.Name() + "/file"
	for _, size := range []int64{0, 8} {
		if err := os.WriteFile(path, []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
		// Change the source on the first header write, after its initial stat.
		wire := mutatingWire{sync.OnceFunc(func() {
			if err := os.Truncate(path, size); err != nil {
				t.Fatal(err)
			}
		})}
		if _, _, err := walk(t.Context(), dir, "file", nil, wire); err != sourceChanged {
			t.Fatalf("truncated to %d: %v", size, err)
		}
	}
}
