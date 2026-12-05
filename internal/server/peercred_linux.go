package server

import "golang.org/x/sys/unix"

func readPeerCred(fd int) (peerCred, error) {
	ucred, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return peerCred{}, err
	}
	return peerCred{UID: int(ucred.Uid), PID: int(ucred.Pid)}, nil
}
