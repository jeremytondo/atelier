package t3

import (
	"net/url"
	"os"

	"golang.org/x/sys/unix"
)

// processUID is the uid pid runs as, from the kernel's process table.
func processUID(pid int) (int, error) {
	if pid <= 0 {
		return 0, os.ErrNotExist
	}
	proc, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return 0, err
	}
	if int(proc.Proc.P_pid) != pid {
		return 0, os.ErrNotExist
	}
	return int(proc.Eproc.Ucred.Uid), nil
}

// ownedListener can't check a listener's owner on macOS without lsof; see
// ownedServer.
func ownedListener(*url.URL, int) error { return nil }
