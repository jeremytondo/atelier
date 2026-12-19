package mactest

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func pullCapacity(string) bool { return false }

// Used by the Linux fixture. Production admission requires Apple silicon.
func renameExclusive(from int, source string, to int, name string) error {
	return unix.Renameat2(from, source, to, name, unix.RENAME_NOREPLACE)
}

func changeTime(st *syscall.Stat_t) syscall.Timespec { return st.Ctim }

// Linux runs only the test doubles, with immutable fixture members.
func created(st *syscall.Stat_t) syscall.Timespec { return st.Ctim }
