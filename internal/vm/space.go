package vm

import (
	"os"

	"golang.org/x/sys/unix"
)

func freeSpace(path string) uint64 {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return 0
	}
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0
	}
	return uint64(st.Bavail) * uint64(st.Bsize)
}
