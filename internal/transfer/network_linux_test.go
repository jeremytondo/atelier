package transfer

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"
)

func TestUnrelatedConnectionDoesNotConsumeExport(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	serverCert, _, err := certificate()
	if err != nil {
		t.Fatal(err)
	}
	receiverCert, receiverPin, err := certificate()
	if err != nil {
		t.Fatal(err)
	}
	peer := netip.MustParseAddr("127.0.0.2")
	done := make(chan error, 1)
	go func() {
		c, err := connect(ctx, pair{peer: peer}, ln, serverCert, receiverPin)
		if err == nil {
			defer c.Close()
			c.SetDeadline(deadline)
			_, err = c.Conn.Write([]byte("verified"))
		}
		done <- err
	}()
	dial := func(ip string) net.Conn {
		t.Helper()
		d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(ip)}}
		c, err := d.DialContext(ctx, "tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		c.SetDeadline(deadline)
		return c
	}
	for range 3 {
		other := dial("127.0.0.3")
		n, err := other.Read(make([]byte, 1))
		other.Close()
		if n != 0 || err != io.EOF {
			t.Fatalf("unexpected client got n=%d err=%v", n, err)
		}
	}
	c := tls.Client(dial(peer.String()), &tls.Config{Certificates: []tls.Certificate{receiverCert}, InsecureSkipVerify: true})
	defer c.Close()
	data, err := io.ReadAll(c)
	if err != nil || string(data) != "verified" {
		t.Fatal(string(data), err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if conn, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second); err == nil {
		conn.Close()
		t.Fatal("export still open")
	}
}
