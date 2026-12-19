package transfer

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
)

const lifetime = job.MaxWait - time.Minute

// Only these fixed diagnostics cross the control boundary. Never return
// a peer's message, filesystem error, or untrusted filename to a job.
type failure string

func (e failure) Error() string { return string(e) }

const (
	denied            failure = "path"
	policyUnavailable failure = "policy"
	unapproved        failure = "unapproved"
	missing           failure = "missing"
	exists            failure = "exists"
	wrongType         failure = "type"
	needRecursive     failure = "recursive"
	identity          failure = "identity"
	sourceChanged     failure = "source_changed"
	portBusy          failure = "port_busy"
	interrupted       failure = "interrupted"
	mismatch          failure = "checksum"
	failed            failure = "stage"
	uncertain         failure = "publication"
)

// The coordinator supplies the role from the connection, never from the peer.
type role string

const (
	source      role = "source"
	destination role = "destination"
)

func (side role) report(e failure) error {
	switch e {
	case policyUnavailable:
		return rpc.Errorf(rpc.CodeRefused, "%s policy is missing or invalid. Check transfers.json and mode 0600", side)
	case unapproved:
		return rpc.Errorf(rpc.CodeRefused, "%s path is not approved by transfers.json", side)
	case missing:
		return rpc.Errorf(rpc.CodeRefused, "%s path or parent is missing", side)
	case denied:
		return rpc.Errorf(rpc.CodeRefused, "%s path or tree entry is unsafe or inaccessible. Check links, mounts and special files", side)
	case exists:
		return rpc.Errorf(rpc.CodeRefused, "%s exists. Set overwrite to replace it", side)
	case wrongType:
		return rpc.Errorf(rpc.CodeRefused, "%s type differs. Overwrite requires two files or two directories", side)
	case needRecursive:
		return rpc.Errorf(rpc.CodeRefused, "%s directory requires recursive=true (-r)", side)
	case identity:
		return rpc.Errorf(rpc.CodeRefused, "%s identity or access changed", side)
	case sourceChanged:
		return rpc.Errorf(rpc.CodeRefused, "%s changed during transfer. Keep source files stable until the copy finishes", side)
	case portBusy:
		return rpc.Errorf(rpc.CodeUnavailable, "TCP port %d is in use on the %s. Check for another transfer", Port, side)
	case mismatch:
		return rpc.Errorf(rpc.CodeRefused, "%s SHA-256 checksum mismatch", side)
	case failed:
		return rpc.Errorf(rpc.CodeUnavailable, "%s cannot stage, sync or publish the copy. Check disk space and permissions", side)
	case uncertain:
		return job.ErrUnverified
	default:
		return rpc.Errorf(rpc.CodeUnavailable, "%s transfer interrupted. Check both peers and TCP %d on the source", side, Port)
	}
}

type request struct {
	Instance, Node, Peer, Path    string
	Receive, Recursive, Overwrite bool
}

type message struct {
	Ready     pin       `json:",omitzero"`
	Progress  int64     `json:",omitempty"`
	Complete  *manifest `json:",omitempty"`
	Publish   *manifest `json:",omitempty"`
	Verifying bool      `json:",omitempty"`
	Published bool      `json:",omitempty"`
	Error     failure   `json:",omitempty"`
}

func send(ctx context.Context, c *websocket.Conn, m message) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if wsjson.Write(ctx, c, m) != nil {
		return interrupted
	}
	return nil
}

type Endpoint struct {
	Network
	Home, Instance string
	Check          func(context.Context) bool
	AllowPath      func(context.Context, string, string, bool, bool) bool
}

func (e Endpoint) Serve(ctx context.Context, c *websocket.Conn) {
	ctx, cancel := context.WithTimeout(ctx, lifetime)
	defer cancel()
	c.SetReadLimit(16 << 10)
	if err := e.run(ctx, cancel, c); err != nil {
		reason, ok := err.(failure)
		if !ok {
			reason = interrupted
		}
		send(ctx, c, message{Error: reason})
	}
}

func (e Endpoint) run(ctx context.Context, cancel context.CancelFunc, c *websocket.Conn) error {
	setup, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	var r request
	if wsjson.Read(setup, c, &r) != nil || r.Instance != e.Instance || r.Node == "" || !e.Check(setup) {
		return identity
	}
	addresses, err := e.addresses(setup, r.Node, r.Peer)
	if err != nil {
		return err
	}
	allowed := func(ctx context.Context, rel string) bool {
		return e.AllowPath == nil || e.AllowPath(ctx, rel, r.Peer, r.Receive, r.Recursive)
	}
	t, err := approveFor(e.Home, r.Path, r.Receive, r.Overwrite, r.Recursive, func(rel string) bool {
		return allowed(setup, rel)
	})
	if err != nil {
		return err
	}
	defer t.parent.Close()
	checkAccess := func(ctx context.Context) error {
		if !e.Check(ctx) || !allowed(ctx, t.rel) {
			return identity
		}
		fresh, err := e.addresses(ctx, r.Node, r.Peer)
		if err != nil || fresh != addresses {
			return identity
		}
		return nil
	}
	cert, key, err := certificate()
	if err != nil {
		return err
	}
	var ln net.Listener
	if !r.Receive {
		ln, err = net.Listen("tcp", netip.AddrPortFrom(addresses.local, Port).String())
		if errors.Is(err, syscall.EADDRINUSE) {
			return portBusy
		}
		if err != nil {
			return interrupted
		}
		defer ln.Close()
	}
	var start message
	if send(setup, c, message{Ready: key}) != nil || wsjson.Read(setup, c, &start) != nil || start.Ready == (pin{}) {
		return interrupted
	}
	stop()

	// Keep reading while the bulk connection is active. A disconnected
	// coordinator or job.cancel closes both the export and the staging area.
	commit := make(chan message)
	go func() {
		var m message
		if wsjson.Read(ctx, c, &m) != nil || !r.Receive || m.Publish == nil {
			cancel()
			return
		}
		select {
		case commit <- m:
		case <-ctx.Done():
		}
	}()
	data, err := connect(ctx, addresses, ln, cert, start.Ready)
	if err != nil {
		return err
	}
	defer data.Close()
	abort := context.AfterFunc(ctx, func() { data.Close() })
	defer abort()
	data.check = func() error {
		if err := checkAccess(ctx); err != nil {
			return err
		}
		return t.recheck()
	}
	if err := data.guard(); err != nil {
		return err
	}
	if !r.Receive {
		result, err := walk(ctx, t.parent, t.name, t.previous, data)
		if err != nil {
			return err
		}
		data.Close()
		if err := data.check(); err != nil {
			return err
		}
		return send(ctx, c, message{Complete: &result})
	}

	s, err := t.stage()
	if err != nil {
		return err
	}
	defer s.cleanup()
	progress := &counter{Reader: data, update: func(n int64) error { return send(ctx, c, message{Progress: n}) }}
	if err := s.receive(progress, r.Recursive); err != nil {
		return err
	}
	data.Close()
	if err := send(ctx, c, message{Progress: progress.total, Verifying: true}); err != nil {
		return err
	}
	result, err := s.verify(ctx)
	if err != nil {
		return err
	}
	if err := send(ctx, c, message{Complete: &result}); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return interrupted
	case m := <-commit:
		if *m.Publish != result {
			return mismatch
		}
	}
	if err := checkAccess(ctx); err != nil {
		return err
	}
	if err := s.publish(ctx); err != nil {
		return err
	}
	return send(ctx, c, message{Published: true})
}

type counter struct {
	io.Reader
	update func(int64) error
	total  int64
	last   time.Time
}

func (c *counter) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	c.total += int64(n)
	if n > 0 && time.Since(c.last) > 250*time.Millisecond {
		c.last = time.Now()
		if c.update(c.total) != nil {
			return 0, interrupted
		}
	}
	return n, err
}
