package transfer

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func promote(from, to int, name string, replace bool) error {
	flags := uint(unix.RENAME_NOREPLACE)
	if replace {
		flags = unix.RENAME_EXCHANGE
	}
	return unix.Renameat2(from, resultName, to, name, flags)
}

// Refuse nested mounts (including bind mounts) in exported trees and
// when cleaning up a replaced directory.
func openAt(parent int, name string, flags int) (int, error) {
	how := unix.OpenHow{Flags: uint64(flags), Resolve: unix.RESOLVE_NO_XDEV}
	if flags&unix.O_CREAT != 0 {
		how.Mode = 0600
	}
	return unix.Openat2(parent, name, &how)
}

func changeTime(stat *syscall.Stat_t) syscall.Timespec { return stat.Ctim }
