package t3

import (
	"bufio"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// ErrNotOwned is returned when the server T3's runtime file points at
// isn't plainly the user's own, so the token isn't sent to it.
var ErrNotOwned = errors.New("the T3 Code server isn't the user's own")

// ownedServer checks, before the token is sent, that the server at origin,
// whose runtime file names pid, is the user's own: pid is alive and runs as
// this user, and, on Linux, every TCP socket listening on origin's port is
// this user's. macOS has no listener check: there, another user's program
// listening on the port where a live process of this user's says T3 is would
// get the token.
func ownedServer(pid int, origin *url.URL) error {
	uid := os.Getuid()
	owner, err := processUID(pid)
	if err != nil {
		return fmt.Errorf("%w: its pid %d: %v", ErrNotOwned, pid, err)
	}
	if owner != uid {
		return fmt.Errorf("%w: its pid %d runs as uid %d, not %d", ErrNotOwned, pid, owner, uid)
	}
	return ownedListener(origin, uid)
}

// procNetTCP are the kernel's tables of TCP sockets on Linux.
var procNetTCP = []string{"/proc/net/tcp", "/proc/net/tcp6"}

// ownedListeners checks that the TCP sockets listening on port, in the
// /proc/net/tcp-format tables files, are uid's, and that there's one.
func ownedListeners(files []string, port, uid int) error {
	found := false
	for _, file := range files {
		f, err := os.Open(file)
		if errors.Is(err, os.ErrNotExist) {
			continue // no IPv6, say
		}
		if err != nil {
			return fmt.Errorf("%w: %v", ErrNotOwned, err)
		}
		lines := bufio.NewScanner(f)
		lines.Scan() // the header
		for lines.Scan() {
			// sl local_address rem_address st tx:rx tr:when retrnsmt uid ...
			fields := strings.Fields(lines.Text())
			if len(fields) < 8 || fields[3] != "0A" { // 0A is LISTEN
				continue
			}
			_, hexPort, ok := strings.Cut(fields[1], ":")
			if p, err := strconv.ParseUint(hexPort, 16, 16); !ok || err != nil || int(p) != port {
				continue
			}
			owner, err := strconv.Atoi(fields[7])
			if err != nil || owner != uid {
				f.Close()
				return fmt.Errorf("%w: a socket listening on port %d belongs to uid %s, not %d", ErrNotOwned, port, fields[7], uid)
			}
			found = true
		}
		err = lines.Err()
		f.Close()
		if err != nil {
			return fmt.Errorf("%w: reading %s: %v", ErrNotOwned, file, err)
		}
	}
	if !found {
		return fmt.Errorf("%w: nothing of uid %d listens on port %d", ErrNotOwned, uid, port)
	}
	return nil
}

// originPort is origin's port, or its scheme's.
func originPort(origin *url.URL) int {
	if p, err := strconv.Atoi(origin.Port()); err == nil {
		return p
	}
	if origin.Scheme == "https" {
		return 443
	}
	return 80
}
