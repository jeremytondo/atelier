package mactest

import (
	"context"
	"net"
	"net/netip"
	"os"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// Restrict ingress as well as the destination address. Never fall back to
// a wildcard, a LAN interface or a socket without the interface pin.
func listenJump(ctx context.Context, addr netip.AddrPort) (net.Listener, error) {
	if !netip.MustParsePrefix("100.64.0.0/10").Contains(addr.Addr()) {
		return nil, os.ErrInvalid
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	for _, iface := range interfaces {
		if !strings.HasPrefix(iface.Name, "utun") || iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			prefix, err := netip.ParsePrefix(a.String())
			if err != nil || prefix.Addr() != addr.Addr() {
				continue
			}
			lc := net.ListenConfig{Control: func(_, _ string, raw syscall.RawConn) error {
				var bindErr error
				if err := raw.Control(func(fd uintptr) {
					bindErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_BOUND_IF, iface.Index)
				}); err != nil {
					return err
				}
				return bindErr
			}}
			return lc.Listen(ctx, "tcp4", addr.String())
		}
	}
	return nil, os.ErrNotExist
}
