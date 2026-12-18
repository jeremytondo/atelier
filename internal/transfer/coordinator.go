package transfer

import (
	"context"
	"fmt"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/jeremytondo/atelier/internal/job"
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
	var results [2]manifest
	for i, c := range []*websocket.Conn{receiver, sender} {
		for {
			var m message
			if wsjson.Read(ctx, c, &m) != nil {
				return nil, interrupted.report()
			}
			if m.Error != "" {
				return nil, m.Error.report()
			}
			if m.Complete != nil {
				results[i] = *m.Complete
				break
			}
			if i == 0 && m.Verifying {
				o.Progress(fmt.Sprintf("Verifying %d bytes on disk", m.Progress), nil)
				continue
			}
			if i != 0 || m.Progress <= 0 {
				return nil, interrupted.report()
			}
			o.Progress(fmt.Sprintf("Received %d bytes", m.Progress), nil)
		}
	}
	if results[0] != results[1] {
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
	if send(finish, receiver, message{Publish: &results[1]}) != nil || wsjson.Read(finish, receiver, &reply) != nil {
		return nil, job.ErrUnverified
	}
	if reply.Error != "" {
		return nil, reply.Error.report()
	}
	if !reply.Published {
		return nil, job.ErrUnverified
	}
	o.Progress("Verified and published", new(100.0))
	return results[0].Result, nil
}
