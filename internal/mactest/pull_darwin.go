package mactest

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func pullCapacity(path string) bool {
	var fs unix.Statfs_t
	ram, err := unix.SysctlUint64("hw.memsize")
	cpus, cpuErr := unix.SysctlUint32("hw.logicalcpu")
	return err == nil && cpuErr == nil && ram >= 16<<30 && cpus >= 4 &&
		unix.Statfs(path, &fs) == nil && fs.Bsize > 0 && fs.Bavail >= (60<<30)/uint64(fs.Bsize)
}

func renameExclusive(from int, source string, to int, name string) error {
	return unix.RenameatxNp(from, source, to, name, unix.RENAME_EXCL)
}

func changeTime(st *syscall.Stat_t) syscall.Timespec { return st.Ctimespec }

func created(st *syscall.Stat_t) syscall.Timespec { return st.Birthtimespec }
