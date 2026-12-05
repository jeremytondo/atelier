//go:build !linux && !darwin

package server

import (
	"fmt"
	"runtime"
)

func readPeerCred(int) (peerCred, error) {
	return peerCred{}, fmt.Errorf("reading peer credentials isn't supported on %s", runtime.GOOS)
}
