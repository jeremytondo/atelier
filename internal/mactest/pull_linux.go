package mactest

import "golang.org/x/sys/unix"

func pullCapacity(string) bool { return false }

// Used by the Linux fixture. Production admission requires Apple silicon.
func installBase(from, to int, name string) error {
	return unix.Renameat2(from, "candidate", to, name, unix.RENAME_NOREPLACE)
}
