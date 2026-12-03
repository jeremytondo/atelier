package server

import (
	"errors"
	"net"
)

// peerCred is who is on the other end of a Unix socket connection, as the
// kernel reports it.
type peerCred struct {
	UID int
	// PID is the peer's process ID at connect time, or 0 if unknown.
	PID int
}

// peerCredentials reads the peer's credentials from a Unix socket connection.
func peerCredentials(c net.Conn) (peerCred, error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return peerCred{}, errors.New("not a Unix socket connection")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return peerCred{}, err
	}
	var cred peerCred
	var credErr error
	if err := raw.Control(func(fd uintptr) { cred, credErr = readPeerCred(int(fd)) }); err != nil {
		return peerCred{}, err
	}
	return cred, credErr
}
