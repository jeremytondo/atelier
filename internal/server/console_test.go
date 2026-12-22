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

func admittedConsole(t *testing.T, ts *testServer) (context.Context, net.Conn, func(context.Context) int) {
	t.Helper()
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
	t.Cleanup(func() { c.Close() })
	viewer := ts.ConsoleViewer(ctx, c)
	if viewer == nil {
		t.Fatal("expected an admitted viewer")
	}
	return ctx, c, viewer
}

func TestConsoleIdentityPressure(t *testing.T) {
	ts := newTestServer(t, nil)
	ctx, c, viewer := admittedConsole(t, ts)
	for range cap(ts.identifying) {
		ts.identifying <- struct{}{}
	}
	if ts.ConsoleViewer(ctx, c) != nil {
		t.Fatal("new viewer admitted with no identity slot")
	}
	for _, check := range []func(context.Context) int{ts.ConsoleAccess, viewer} {
		result := make(chan int, 1)
		go func() { result <- check(ctx) }()
		select {
		case status := <-result:
			t.Fatalf("live check returned %d before an identity slot was available", status)
		case <-time.After(25 * time.Millisecond):
		}
		<-ts.identifying
		if status := <-result; status != http.StatusOK {
			t.Fatalf("live check did not recover after contention: %d", status)
		}
		ts.identifying <- struct{}{}
	}
}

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
	ctx, c, viewer := admittedConsole(t, ts)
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
