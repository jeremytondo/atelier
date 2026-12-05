package t3

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestParseOrigin(t *testing.T) {
	for raw, want := range map[string]string{
		"http://127.0.0.1:3773":  "http://127.0.0.1:3773",
		"http://127.0.0.1:3773/": "http://127.0.0.1:3773",
		"http://[::1]:3773":      "http://[::1]:3773",
		"https://127.0.0.2":      "https://127.0.0.2",
		"http://127.9.8.7:1":     "http://127.9.8.7:1",
	} {
		got, err := parseOrigin(raw)
		if err != nil || got.String() != want {
			t.Errorf("parseOrigin(%q) = %v, %v, want %s", raw, got, err, want)
		}
	}
	for _, raw := range []string{
		"",
		"127.0.0.1:3773",
		"ftp://127.0.0.1",
		"http:127.0.0.1",
		"http://user:pw@127.0.0.1:3773",
		"http://127.0.0.1:3773/mcp",
		"http://127.0.0.1:3773?x=1",
		"http://127.0.0.1:3773/?",
		"http://127.0.0.1:3773#x",
		"http://10.0.0.5:3773",
		"https://ws1.tail1234.ts.net",
		"http://localhost.example.com",
		"http://0.0.0.0:3773",
		"http://localhost:3773",
		"http://LOCALHOST:3773",
		"http://[::ffff:127.0.0.1]:3773",
		"http://[::1%25lo]:3773",
		"http://[::2]:3773",
	} {
		if got, err := parseOrigin(raw); err == nil {
			t.Errorf("parseOrigin(%q) = %v, want an error", raw, got)
		}
	}
}

// TestOwnedListeners trusts a port only when every socket listening on it
// is the user's.
func TestOwnedListeners(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	const header = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	// 0EBD is port 3773; 0A is LISTEN, 01 ESTABLISHED.
	tcp := write("tcp", header+
		"   0: 0100007F:0EBD 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 1 1 0\n"+
		"   1: 0100007F:0EBD 0100007F:D431 01 00000000:00000000 00:00000000 00000000     0        0 2 1 0\n")
	theirs := write("tcp6", header+
		"   0: 00000000000000000000000001000000:0EBD 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 3 1 0\n")
	missing := filepath.Join(dir, "none")
	if err := ownedListeners([]string{tcp, missing}, 3773, 1000); err != nil {
		t.Errorf("our listener = %v", err)
	}
	for name, tc := range map[string]struct {
		files     []string
		port, uid int
	}{
		"another user's":          {[]string{tcp, theirs}, 3773, 1000},
		"only another user's":     {[]string{tcp}, 3773, 1001},
		"nothing on the port":     {[]string{tcp}, 3774, 1000},
		"only a connection on it": {[]string{write("conn", header+"   0: 0100007F:0EBD 0100007F:D431 01 00000000:00000000 00:00000000 00000000  1000        0 2 1 0\n")}, 3773, 1000},
	} {
		if err := ownedListeners(tc.files, tc.port, tc.uid); !errors.Is(err, ErrNotOwned) {
			t.Errorf("%s: %v, want ErrNotOwned", name, err)
		}
	}
}
