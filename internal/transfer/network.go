package transfer

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"net"
	"net/netip"
	"time"

	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
)

// No address or port in the copy request. Both participants resolve the
// selected stable ID locally, including on a managed, tagged machine.
const Port = 28443

type Network struct {
	Status func(context.Context) (tailscale.Status, error)
	WhoIs  func(context.Context, netip.Addr) (tailscale.WhoIs, error)
}

type pair struct{ local, peer netip.Addr }

func (n Network) addresses(ctx context.Context, self, peer string) (pair, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	st, err := n.Status(ctx)
	if err != nil || !st.Running() || st.Self == nil || st.Self.ID == "" || st.Self.ShareeNode || peer == "" || peer == st.Self.ID || self != "" && self != st.Self.ID {
		return pair{}, identity
	}
	var other *tailscale.Node
	for _, p := range st.Peer {
		if p != nil && p.ID == peer {
			if other != nil || !p.Online || p.ShareeNode {
				return pair{}, identity
			}
			other = p
		}
	}
	if other == nil {
		return pair{}, identity
	}
	// Both hosts must choose the same family regardless of address order.
	for _, bits := range []int{32, 128} {
		for _, local := range st.Self.TailscaleIPs {
			a, err := netip.ParseAddr(local)
			if err != nil || a.IsUnspecified() || a.BitLen() != bits {
				continue
			}
			for _, remote := range other.TailscaleIPs {
				b, err := netip.ParseAddr(remote)
				if err != nil || a.BitLen() != b.BitLen() || b.IsUnspecified() || b == a {
					continue
				}
				who, err := n.WhoIs(ctx, b)
				if err != nil || who.Node == nil || who.Node.StableID != peer || who.Node.Sharer != 0 {
					return pair{}, identity
				}
				return pair{a, b}, nil
			}
		}
	}
	return pair{}, identity
}

func (n Network) PeerIP(ctx context.Context, node string) (netip.Addr, error) {
	p, err := n.addresses(ctx, "", node)
	return p.peer, err
}

type pin [32]byte

// Exchange only public certificate fingerprints on the two admitted
// control connections. Each private key lives for a single transfer.
func certificate() (tls.Certificate, pin, error) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return tls.Certificate{}, pin{}, failed
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now(), NotAfter: time.Now().Add(lifetime)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, pub, key)
	if err != nil {
		return tls.Certificate{}, pin{}, failed
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, sha256.Sum256(der), nil
}

func connect(ctx context.Context, addrs pair, ln net.Listener, cert tls.Certificate, expected pin) (*bulkConn, error) {
	setup, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	config := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		// The one-use pin replaces PKI and DNS on both ends.
		InsecureSkipVerify: true,
		VerifyConnection: func(s tls.ConnectionState) error {
			if len(s.PeerCertificates) != 1 || sha256.Sum256(s.PeerCertificates[0].Raw) != expected {
				return identity
			}
			return nil
		},
	}
	var c *tls.Conn
	if ln != nil {
		closeListener := context.AfterFunc(setup, func() { ln.Close() })
		defer closeListener()
		// An unrelated connection cannot consume the export or extend
		// the setup deadline. Only the selected node gets a TLS handshake.
		for {
			raw, err := ln.Accept()
			if err != nil {
				return nil, interrupted
			}
			if raw.RemoteAddr().(*net.TCPAddr).AddrPort().Addr().Unmap() != addrs.peer.Unmap() {
				raw.Close()
				continue
			}
			ln.Close()
			config.ClientAuth = tls.RequireAnyClientCert
			c = tls.Server(raw, config)
			break
		}
	} else {
		d := net.Dialer{LocalAddr: net.TCPAddrFromAddrPort(netip.AddrPortFrom(addrs.local, 0))}
		raw, err := d.DialContext(setup, "tcp", netip.AddrPortFrom(addrs.peer, Port).String())
		if err != nil {
			return nil, interrupted
		}
		c = tls.Client(raw, config)
	}
	if c.HandshakeContext(setup) != nil {
		c.Close()
		return nil, identity
	}
	return &bulkConn{Conn: c}, nil
}

// A stalled bulk peer must not keep an export or staging directory
// indefinitely. Active copies renew the deadline with each operation.
type bulkConn struct {
	net.Conn
	check   func() error
	checked time.Time
}

// Only the single bulk reader or writer calls guard. Long-running
// transfers lose access when admission, policy or identity changes.
func (c *bulkConn) guard() error {
	if time.Since(c.checked) < 10*time.Second {
		return nil
	}
	if err := c.check(); err != nil {
		return err
	}
	c.checked = time.Now()
	return nil
}

func (c *bulkConn) Read(p []byte) (int, error) {
	if err := c.guard(); err != nil {
		return 0, err
	}
	c.SetReadDeadline(time.Now().Add(time.Minute))
	return c.Conn.Read(p)
}

func (c *bulkConn) Write(p []byte) (int, error) {
	if err := c.guard(); err != nil {
		return 0, err
	}
	c.SetWriteDeadline(time.Now().Add(time.Minute))
	return c.Conn.Write(p)
}
