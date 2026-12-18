package transfer

import (
	"context"
	"fmt"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
)

// Participant is selected before the coordinator accepts a job.
type Participant struct {
	Instance, Node, Path string
	Dial                 func(context.Context) (*websocket.Conn, error)
	Check                func(context.Context) bool
}

func (p Participant) prepare(ctx context.Context, peer string, receive, recursive, overwrite bool) (*websocket.Conn, pin, error) {
	c, err := p.Dial(ctx)
	if err != nil {
		code := rpc.AsError(err).Data.Code
		if err == identity || code == rpc.CodeRefused {
			return nil, pin{}, identity.report()
		}
		if code == rpc.CodeNotSupported {
			return nil, pin{}, rpc.NewError(rpc.CodeNotSupported, "peer does not support transfers. Check its Atelier version and enable fleet")
		}
		return nil, pin{}, interrupted.report()
	}
	c.SetReadLimit(4096)
	var m message
	r := request{p.Instance, p.Node, peer, p.Path, receive, recursive, overwrite}
	if wsjson.Write(ctx, c, r) != nil || wsjson.Read(ctx, c, &m) != nil || m.Ready == (pin{}) || m.Error != "" {
		c.CloseNow()
		return nil, pin{}, m.Error.report()
	}
	return c, m.Ready, nil
}

func Copy(ctx context.Context, o *job.Job, src, dst Participant, recursive, overwrite bool) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, lifetime)
	defer cancel()
	setup, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	o.Logf("Checking both hosts and approved paths.")
	o.Progress("Authorizing copy", nil)
	if !src.Check(setup) || !dst.Check(setup) {
		return nil, identity.report()
	}
	receiver, receiverPin, err := dst.prepare(setup, src.Node, true, recursive, overwrite)
	if err != nil {
		return nil, err
	}
	defer receiver.CloseNow()
	sender, senderPin, err := src.prepare(setup, dst.Node, false, recursive, false)
	if err != nil {
		return nil, err
	}
	defer sender.CloseNow()
	if !src.Check(setup) || !dst.Check(setup) {
		return nil, identity.report()
	}
	if send(setup, sender, message{Ready: receiverPin}) != nil || send(setup, receiver, message{Ready: senderPin}) != nil {
		return nil, interrupted.report()
	}
	stop()
	o.Logf("Transferring directly from source to destination.")
	o.Progress("Copying", nil)
	// Neither the data stream nor its filenames pass through this job.
	received, reason := completion(ctx, receiver, o)
	if reason != "" && reason != interrupted {
		return nil, reason.report()
	}
	// Closing a refused source tree looks like premature EOF at the
	// receiver. Give the sender a bounded chance to explain the failure.
	senderCtx := ctx
	if reason == interrupted {
		var stopRead context.CancelFunc
		senderCtx, stopRead = context.WithTimeout(ctx, 2*time.Second)
		defer stopRead()
	}
	sent, sourceErr := completion(senderCtx, sender, nil)
	if sourceErr != "" {
		return nil, sourceErr.report()
	}
	if reason != "" {
		return nil, reason.report()
	}
	if received != sent {
		return nil, mismatch.report()
	}
	if !src.Check(ctx) || !dst.Check(ctx) {
		return nil, identity.report()
	}
	if !o.TrySetUncancelable() {
		return nil, context.Canceled
	}
	o.Logf("Verified all file checksums. Publishing the complete copy.")
	finish, done := context.WithTimeout(ctx, 30*time.Second)
	defer done()
	var reply message
	if send(finish, receiver, message{Publish: &sent}) != nil || wsjson.Read(finish, receiver, &reply) != nil {
		return nil, job.ErrUnverified
	}
	if reply.Error != "" {
		return nil, reply.Error.report()
	}
	if !reply.Published {
		return nil, job.ErrUnverified
	}
	o.Progress("Verified and published", new(100.0))
	return received.Result, nil
}

// Only the receiver reports progress. A completion contains either a
// manifest or a fixed diagnostic, never both.
func completion(ctx context.Context, c *websocket.Conn, o *job.Job) (manifest, failure) {
	for {
		var m message
		if wsjson.Read(ctx, c, &m) != nil {
			return manifest{}, interrupted
		}
		if m.Error != "" {
			return manifest{}, m.Error
		}
		if m.Complete != nil {
			return *m.Complete, ""
		}
		switch {
		case o == nil:
			return manifest{}, interrupted
		case m.Verifying:
			o.Progress(fmt.Sprintf("Verifying %d bytes on disk", m.Progress), nil)
		case m.Progress > 0:
			o.Progress(fmt.Sprintf("Received %d bytes", m.Progress), nil)
		default:
			return manifest{}, interrupted
		}
	}
}
