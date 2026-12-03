package t3

import (
	"net/url"
	"os"
	"strconv"
	"syscall"
)

// processUID is the uid pid runs as, from /proc.
func processUID(pid int) (int, error) {
	if pid <= 0 {
		return 0, os.ErrNotExist
	}
	info, err := os.Stat("/proc/" + strconv.Itoa(pid))
	if err != nil {
		return 0, err
	}
	return int(info.Sys().(*syscall.Stat_t).Uid), nil
}

func ownedListener(origin *url.URL, uid int) error {
	return ownedListeners(procNetTCP, originPort(origin), uid)
}
