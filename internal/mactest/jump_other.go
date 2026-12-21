//go:build !darwin

package mactest

import (
	"context"
	"net"
	"net/netip"
	"os"
)

func listenJump(context.Context, netip.AddrPort) (net.Listener, error) { return nil, os.ErrInvalid }
