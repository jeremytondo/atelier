package transfer

import (
	"context"
	"io"
	"net"
	"net/netip"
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
	denied        failure = "path"
	exists        failure = "exists"
	needRecursive failure = "recursive"
	identity      failure = "identity"
	interrupted   failure = "interrupted"
	mismatch      failure = "checksum"
	failed        failure = "stage"
	uncertain     failure = "publication"
)

func (e failure) report() error {
	switch e {
	case denied:
		return rpc.NewError(rpc.CodeRefused, "unapproved, missing or unsafe path. Check transfers.json and existing parent directories on both hosts")
	case exists:
		return rpc.NewError(rpc.CodeRefused, "destination exists. Set overwrite to replace it")
	case needRecursive:
		return rpc.NewError(rpc.CodeRefused, "directory requires recursive=true (-r)")
	case identity:
		return rpc.NewError(rpc.CodeRefused, "transfer identity or access changed")
	case mismatch:
		return rpc.NewError(rpc.CodeRefused, "SHA-256 checksum mismatch")
	case failed:
		return rpc.NewError(rpc.CodeUnavailable, "cannot stage or publish the copy")
	case uncertain:
		return job.ErrUnverified
	default:
		return rpc.NewError(rpc.CodeUnavailable, "transfer interrupted. Check both peers and TCP 8081 on the source")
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
	t, err := approve(e.Home, r.Path, r.Receive, r.Overwrite, r.Recursive)
	if err != nil {
		return err
	}
	defer t.parent.Close()
	recheck := func(ctx context.Context) error {
		if !e.Check(ctx) {
			return identity
		}
		fresh, err := e.addresses(ctx, r.Node, r.Peer)
		if err != nil || fresh != addresses {
			return identity
		}
		next, err := approve(e.Home, r.Path, r.Receive, r.Overwrite, r.Recursive)
		if err != nil {
			return err
		}
		defer next.parent.Close()
		if !t.unchanged(next) {
			return denied
		}
		return nil
	}
	cert, key, err := certificate()
	if err != nil {
		return err
	}
	var ln net.Listener
	if !r.Receive {
		ln, err = net.Listen("tcp", netip.AddrPortFrom(addresses.local, port).String())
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
	data.check = func() error { return recheck(ctx) }
	if err := data.guard(); err != nil {
		return err
	}
	if !r.Receive {
		result, _, err := walk(ctx, t.parent, t.name, t.previous, data)
		if err != nil {
			return err
		}
		data.Close()
		if err := recheck(ctx); err != nil {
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
	result, seal, err := walk(ctx, s.dir, resultName, nil, io.Discard)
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
	if err := recheck(ctx); err != nil {
		return err
	}
	// Recheck the entire tree after the coordinator round trip. This
	// also detects an exchanged staged file, even if the size is unchanged.
	if _, current, err := walk(ctx, s.dir, resultName, nil, nil); err != nil || current != seal {
		return mismatch
	}
	if ctx.Err() != nil {
		return interrupted
	}
	if err := s.publish(); err != nil {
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
	if time.Since(c.last) > 250*time.Millisecond {
		c.last = time.Now()
		if c.update(c.total) != nil {
			return 0, interrupted
		}
	}
	return n, err
}
