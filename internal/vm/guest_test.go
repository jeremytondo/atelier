package vm

import (
	"bytes"
	"context"
	"crypto/des"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"image/color"
	"io"
	"math/bits"
	"net"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/jeremytondo/atelier/internal/rpc"
)

func direct(ctx context.Context, addr string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
}

// sshServer runs each command with the local shell, as a guest would.
func sshServer(t *testing.T) sshGuest {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	config := &ssh.ServerConfig{PasswordCallback: func(c ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) {
		if c.User() != "admin" || string(p) != "admin" {
			return nil, errors.New("wrong login")
		}
		return nil, nil
	}}
	config.AddHostKey(signer)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				_, chans, reqs, err := ssh.NewServerConn(conn, config)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for c := range chans {
					ch, reqs, _ := c.Accept()
					for r := range reqs {
						r.Reply(r.Type == "exec", nil)
						if r.Type != "exec" {
							continue
						}
						cmd := exec.Command("/bin/sh", "-c", string(r.Payload[4:]))
						cmd.Stdin, cmd.Stdout, cmd.Stderr = ch, ch, ch.Stderr()
						cmd.Run()
						ch.SendRequest("exit-status", false, binary.BigEndian.AppendUint32(nil, uint32(cmd.ProcessState.ExitCode())))
						ch.Close()
					}
				}
			}()
		}
	}()
	return sshGuest{l.Addr().String(), direct}
}

func TestGuestCommands(t *testing.T) {
	g := sshServer(t)
	arg := `it's "$HOME" ; $(false) *`
	out, err := g.run(t.Context(), command{argv: []string{"/bin/sh", "-c", `printf %s "$1"; cat; echo bad >&2; exit 3`, "sh", arg}, stdin: []byte("|in")})
	if err != nil || out.code != 3 || string(out.stdout) != arg+"|in" || string(out.stderr) != "bad\n" {
		t.Fatalf("%+v %v", out, err)
	}
	out, err = g.run(t.Context(), command{argv: []string{"/bin/sh", "-c", "head -c 5000 /dev/zero"}, limit: 100})
	if err != nil || len(out.stdout) != 100 || !out.stdoutTruncated || out.stderrTruncated {
		t.Fatalf("%d %v", len(out.stdout), err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, err := g.run(ctx, command{argv: []string{"/bin/sleep", "2"}}); err == nil || rpc.AsError(err).Data.Code != rpc.CodeTimeout || !strings.Contains(err.Error(), "unknown") {
		t.Fatalf("timeout: %v", err)
	}
	if _, err := (sshGuest{"127.0.0.1:1", direct}).run(t.Context(), command{argv: []string{"true"}}); err == nil || !strings.Contains(err.Error(), "nothing ran") {
		t.Fatalf("unreachable: %v", err)
	}
}

func TestGuestFiles(t *testing.T) {
	g := sshServer(t)
	path := filepath.Join(t.TempDir(), "a file's name")
	want := make([]byte, chunkLimit+1000)
	rand.Read(want)
	size, err := write(t.Context(), g, path, 0, want[:chunkLimit])
	if err != nil || size != chunkLimit {
		t.Fatal(size, err)
	}
	if size, err = write(t.Context(), g, path, size, want[chunkLimit:]); err != nil || size != int64(len(want)) {
		t.Fatal(size, err)
	}
	// A replayed chunk must not be appended twice.
	if _, err := write(t.Context(), g, path, chunkLimit, want[chunkLimit:]); err == nil || !strings.Contains(err.Error(), "525288 bytes") {
		t.Fatalf("replay: %v", err)
	}
	var got []byte
	for int64(len(got)) < size {
		data, total, err := readFile(t.Context(), g, path, int64(len(got)))
		if err != nil || total != size || len(data) == 0 {
			t.Fatal(len(data), total, err)
		}
		got = append(got, data...)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("contents differ")
	}
	if data, _, err := readFile(t.Context(), g, path, size+5); err != nil || len(data) != 0 {
		t.Fatal("past the end:", len(data), err)
	}
	if _, _, err := readFile(t.Context(), g, path+"-missing", 0); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatal(err)
	}
}

// vncServer speaks like macOS's: it refuses a client without DesktopSize,
// resizes before the first frame and splits that frame in two.
func vncServer(t *testing.T, password string) (url string, input <-chan []byte) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	got := make(chan []byte, 1)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		read := func(n int) []byte { b := make([]byte, n); io.ReadFull(conn, b); return b }
		be := binary.BigEndian
		io.WriteString(conn, "RFB 003.008\n")
		read(12)
		conn.Write([]byte{2, 30, 2})
		read(1)
		challenge := []byte("0123456789abcdef")
		conn.Write(challenge)
		key := make([]byte, 8)
		copy(key, password)
		for i := range key {
			key[i] = bits.Reverse8(key[i])
		}
		block, _ := des.NewCipher(key)
		answer := read(16)
		block.Decrypt(answer[:8], answer[:8])
		block.Decrypt(answer[8:], answer[8:])
		if !bytes.Equal(answer, challenge) {
			conn.Write([]byte{0, 0, 0, 1})
			return
		}
		conn.Write([]byte{0, 0, 0, 0})
		read(1)
		init := be.AppendUint16(be.AppendUint16(nil, 2), 2)
		init = append(init, make([]byte, 16)...)
		conn.Write(append(be.AppendUint32(init, 2), "vm"...))
		read(20)
		if setup := read(12); int32(be.Uint32(setup[8:])) != encodingDesktopSize {
			t.Error("client did not declare DesktopSize, which kills a real VM")
			return
		}
		rect := func(x, y, w, h uint16, encoding int32, pixels ...byte) []byte {
			var b []byte
			for _, v := range []uint16{x, y, w, h} {
				b = be.AppendUint16(b, v)
			}
			return append(be.AppendUint32(b, uint32(encoding)), pixels...)
		}
		update := func(r []byte) { conn.Write(append([]byte{0, 0, 0, 1}, r...)) }
		var seen []byte
		frames := 0
		for {
			kind := make([]byte, 1)
			if _, err := io.ReadFull(conn, kind); err != nil {
				got <- seen
				return
			}
			switch kind[0] {
			case 3:
				read(9)
				if frames++; frames == 1 {
					update(rect(0, 0, 3, 2, encodingDesktopSize))
					continue
				}
				conn.Write([]byte{2})
				update(rect(0, 0, 3, 1, encodingRaw, bytes.Repeat([]byte{1, 2, 3, 0}, 3)...))
				update(rect(0, 1, 3, 1, encodingRaw, bytes.Repeat([]byte{4, 5, 6, 0}, 3)...))
			case 4:
				seen = append(append(seen, 4), read(7)...)
			case 5:
				seen = append(append(seen, 5), read(5)...)
			}
		}
	}()
	return "vnc://:" + password + "@" + l.Addr().String(), got
}

func TestScreen(t *testing.T) {
	url, input := vncServer(t, "longer-than-eight")
	img, err := drive(t.Context(), url, []event{{kind: pointer, x: 1, y: 1, mask: 1}, {kind: keyDown, key: keyShift}}, true)
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != 3 || b.Dy() != 2 || img.At(2, 0) != (color.RGBA{3, 2, 1, 255}) || img.At(0, 1) != (color.RGBA{6, 5, 4, 255}) {
		t.Fatalf("wrong image %v %v %v", b, img.At(2, 0), img.At(0, 1))
	}
	if want, got := []byte{5, 1, 0, 1, 0, 1, 4, 1, 0, 0, 0, 0, 0xff, 0xe1}, <-input; !bytes.Equal(got, want) {
		t.Fatalf("sent %v", got)
	}
	url, _ = vncServer(t, "right")
	wrong := strings.Replace(url, "right", "wrong", 1)
	if _, err := drive(t.Context(), wrong, nil, true); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("wrong password: %v", err)
	}
	url, input = vncServer(t, "right")
	if _, err := drive(t.Context(), url, []event{{kind: keyDown, key: 'a'}, {kind: pointer, x: 9}}, false); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("out of bounds: %v", err)
	}
	if got := <-input; len(got) != 0 {
		t.Fatalf("sent %v before checking bounds", got)
	}
}

func TestActions(t *testing.T) {
	keys := func(a action) (out []uint32) {
		t.Helper()
		list, err := events([]action{a})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range list {
			if e.kind == keyDown {
				out = append(out, e.key)
			}
		}
		return out
	}
	if got := keys(action{Kind: typeText, Text: "aB!\n"}); !slices.Equal(got, []uint32{'a', keyShift, 'B', keyShift, '!', keyReturn}) {
		t.Errorf("typed %x", got)
	}
	if got := keys(action{Kind: pressKey, Key: "Cmd+Shift+g"}); !slices.Equal(got, []uint32{0xffe9, keyShift, 'g'}) {
		t.Errorf("pressed %x", got)
	}
	n := 5
	for _, a := range []action{{Kind: click, X: &n}, {Kind: drag, X: &n, Y: &n}, {Kind: typeText, Text: "é"}, {Kind: pressKey, Key: "hyper+a"}, {Kind: pressKey}, {Kind: wait, Seconds: 31}} {
		if _, err := events([]action{{Kind: pressKey, Key: "a"}, a}); err == nil || !strings.Contains(err.Error(), "action 2") {
			t.Errorf("%+v: %v", a, err)
		}
	}
}
