package server

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/host"
	"github.com/jeremytondo/atelier/internal/testutil"
)

func TestConsoleAddressWarning(t *testing.T) {
	var warning, offline atomic.Bool
	ts := newTestServer(t, func(cfg *Config, _ *Server) {
		if cfg != nil {
			cfg.TailnetAddrs = func(ctx context.Context) ([]netip.Addr, error) {
				if offline.Load() {
					return nil, host.ErrOffTailnet
				}
				if warning.Load() {
					return nil, context.DeadlineExceeded
				}
				return loopbackTailnet(ctx)
			}
		}
	})
	owner := make(chan context.Context, 1)
	ts.SetConsole(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		owner <- context.WithoutCancel(r.Context())
	}))
	if resp, _ := ts.serve.do(t, "GET", ConsolePath, nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatal(resp.StatusCode)
	}
	ctx := <-owner
	c, err := net.DialTimeout("tcp", ts.serve.addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	viewer := ts.ConsoleViewer(ctx, c)
	if viewer == nil {
		t.Fatal("expected an admitted viewer")
	}
	check := func(want int) {
		t.Helper()
		if control, raw := ts.ConsoleAccess(ctx), viewer(ctx); control != want || raw != want {
			t.Fatalf("control %d, viewer %d, want %d", control, raw, want)
		}
	}
	check(http.StatusOK)
	warning.Store(true)
	ts.RefreshConsoleAddress()
	testutil.WaitFor(t, time.Second, func() bool { return ts.ConsoleAddress() == "" })
	check(http.StatusServiceUnavailable)
	if ts.ConsoleViewer(ctx, c) != nil {
		t.Fatal("new viewer admitted with uncertain binding")
	}
	offline.Store(true)
	ts.RefreshConsoleAddress()
	testutil.WaitFor(t, time.Second, func() bool { return !ts.tailnetBound(netip.MustParseAddr("127.0.0.1")) })
	check(http.StatusForbidden)
}
