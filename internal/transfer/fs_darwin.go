package transfer

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func promote(from, to int, name string, replace bool) error {
	flags := uint32(unix.RENAME_EXCL)
	if replace {
		flags = unix.RENAME_SWAP
	}
	return unix.RenameatxNp(from, resultName, to, name, flags)
}

func openAt(parent int, name string, flags int) (int, error) {
	fd, err := unix.Openat(parent, name, flags, 0600)
	if err != nil {
		return -1, err
	}
	var a, b unix.Stat_t
	if unix.Fstat(parent, &a) != nil || unix.Fstat(fd, &b) != nil || a.Dev != b.Dev {
		unix.Close(fd)
		return -1, denied
	}
	return fd, nil
}

func changeTime(stat *syscall.Stat_t) syscall.Timespec { return stat.Ctimespec }
