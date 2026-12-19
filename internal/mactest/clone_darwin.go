package mactest

import (
	"os"

	"golang.org/x/sys/unix"
)

// Never fall back to streaming a VM disk if the volume cannot clone it.
func cloneFile(src *os.File, dst *os.Root, name string) (*os.File, error) {
	dir, err := dst.Open(".")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	if err := unix.Fclonefileat(int(src.Fd()), int(dir.Fd()), name, 0); err != nil {
		return nil, err
	}
	return openMember(dst, name)
}
