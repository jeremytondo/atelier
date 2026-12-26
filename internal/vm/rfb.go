package vm

import (
	"bufio"
	"context"
	"crypto/des"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
	"math/bits"
	"net"
	"net/url"
	"time"

	"github.com/jeremytondo/atelier/internal/rpc"
)

// event is one step of input. The zero kind only pauses.
type event struct {
	kind  eventKind
	x, y  int
	mask  uint8  // Buttons held, for pointer.
	key   uint32 // X11 keysym, for keyDown and keyUp.
	after time.Duration
}

type eventKind int

const (
	pause eventKind = iota
	pointer
	keyDown
	keyUp
)

const (
	encodingRaw = 0
	// macOS's screen server kills the whole VM when a client doesn't
	// declare DesktopSize. Never leave it out of SetEncodings.
	encodingDesktopSize = -223

	maxDimension = 8192
)

// drive sends events to a VM's screen in order, then returns the screen if
// capture is set. It needs nothing in the guest, so it works on permission
// prompts and System Settings too. See holdScreen before changing how often it
// connects.
func drive(ctx context.Context, url string, events []event, capture bool) (image.Image, error) {
	c, err := connect(ctx, url)
	if err != nil {
		return nil, rpc.Errorf(rpc.CodeUnavailable, "could not open the VM's screen, and no input was sent: %v. If vm.list shows the VM stopped, its disk is kept, so use vm.start", err)
	}
	defer c.Close()
	defer context.AfterFunc(ctx, func() { c.SetDeadline(time.Now().Add(time.Second)) })()
	for _, e := range events {
		if e.kind == pointer && (e.x >= c.width || e.y >= c.height) {
			return nil, rpc.Errorf(rpc.CodeBadRequest, "%d,%d is outside the %dx%d screen. No input was sent", e.x, e.y, c.width, c.height).WithField("actions")
		}
	}
	for i, e := range events {
		if err := c.send(e); err != nil {
			return nil, partial(i, len(events), err)
		}
		select {
		case <-ctx.Done():
			// Don't leave a button or key held down.
			c.release(events[:i+1])
			return nil, partial(i+1, len(events), ctx.Err())
		case <-time.After(e.after):
		}
	}
	// Without a capture, a frame still shows that the server took the input,
	// which closing the connection early could discard.
	c.SetReadDeadline(time.Now().Add(20 * time.Second))
	img, err := c.frame()
	if err != nil {
		return nil, rpc.Errorf(rpc.CodeUnavailable, "any input was sent, but reading the screen failed: %v", err)
	}
	if !capture {
		return nil, nil
	}
	return img, nil
}

func connect(ctx context.Context, address string) (*rfbConn, error) {
	u, err := url.Parse(address)
	if err != nil || u.User == nil {
		return nil, errors.New("its address is missing")
	}
	password, _ := u.User.Password()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", u.Host)
	if err != nil {
		return nil, err
	}
	inTime := context.AfterFunc(ctx, func() { conn.Close() })
	c, err := handshake(conn, password)
	if !inTime() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

func partial(sent, total int, err error) error {
	return rpc.Errorf(rpc.CodeUnavailable, "input stopped after %d of %d events. Take a screenshot before continuing: %v", sent, total, err)
}

type rfbConn struct {
	net.Conn
	r             *bufio.Reader
	width, height int
	pix           *image.RGBA
	covered       int // Pixels received since the last request.
}

func handshake(conn net.Conn, password string) (*rfbConn, error) {
	c := &rfbConn{Conn: conn, r: bufio.NewReaderSize(conn, 64<<10)}
	banner := make([]byte, 12)
	if _, err := io.ReadFull(c.r, banner); err != nil {
		return nil, err
	}
	if string(banner[:4]) != "RFB " {
		return nil, errors.New("not a VNC server")
	}
	if _, err := io.WriteString(c, "RFB 003.008\n"); err != nil {
		return nil, err
	}
	n, err := c.r.ReadByte()
	if err != nil {
		return nil, err
	}
	types := make([]byte, n)
	if _, err := io.ReadFull(c.r, types); err != nil {
		return nil, err
	}
	const vncAuth = 2
	found := false
	for _, t := range types {
		found = found || t == vncAuth
	}
	if !found {
		return nil, fmt.Errorf("no password authentication among %v", types)
	}
	if _, err := c.Write([]byte{vncAuth}); err != nil {
		return nil, err
	}
	challenge := make([]byte, 16)
	if _, err := io.ReadFull(c.r, challenge); err != nil {
		return nil, err
	}
	// VNC keys DES with the password's first 8 bytes, each bit-reversed.
	key := make([]byte, 8)
	copy(key, password)
	for i := range key {
		key[i] = bits.Reverse8(key[i])
	}
	block, err := des.NewCipher(key)
	if err != nil {
		return nil, err
	}
	block.Encrypt(challenge[:8], challenge[:8])
	block.Encrypt(challenge[8:], challenge[8:])
	if _, err := c.Write(challenge); err != nil {
		return nil, err
	}
	result, err := c.u32()
	if err != nil {
		return nil, err
	}
	if result != 0 {
		return nil, errors.New("the screen password was refused")
	}
	if _, err := c.Write([]byte{1}); err != nil { // Shared.
		return nil, err
	}
	init := make([]byte, 24)
	if _, err := io.ReadFull(c.r, init); err != nil {
		return nil, err
	}
	if err := c.resize(binary.BigEndian.Uint16(init), binary.BigEndian.Uint16(init[2:])); err != nil {
		return nil, err
	}
	if err := c.skip(int64(binary.BigEndian.Uint32(init[20:]))); err != nil {
		return nil, err
	}
	// 32-bit little-endian BGRX.
	setup := []byte{0, 0, 0, 0, 32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 16, 8, 0, 0, 0, 0}
	setup = append(setup, 2, 0, 0, 2)
	setup = binary.BigEndian.AppendUint32(setup, encodingRaw)
	desktopSize := int32(encodingDesktopSize)
	setup = binary.BigEndian.AppendUint32(setup, uint32(desktopSize))
	_, err = c.Write(setup)
	return c, err
}

func (c *rfbConn) resize(w, h uint16) error {
	if w == 0 || h == 0 || w > maxDimension || h > maxDimension {
		return fmt.Errorf("unusable screen size %dx%d", w, h)
	}
	c.width, c.height = int(w), int(h)
	c.pix = image.NewRGBA(image.Rect(0, 0, c.width, c.height))
	return nil
}

func (c *rfbConn) u32() (uint32, error) {
	var b [4]byte
	_, err := io.ReadFull(c.r, b[:])
	return binary.BigEndian.Uint32(b[:]), err
}

func (c *rfbConn) skip(n int64) error {
	_, err := io.CopyN(io.Discard, c.r, n)
	return err
}

func (c *rfbConn) send(e event) error {
	var msg []byte
	switch e.kind {
	case pointer:
		msg = []byte{5, e.mask}
		msg = binary.BigEndian.AppendUint16(msg, uint16(e.x))
		msg = binary.BigEndian.AppendUint16(msg, uint16(e.y))
	case keyDown, keyUp:
		msg = []byte{4, 0, 0, 0}
		if e.kind == keyDown {
			msg[1] = 1
		}
		msg = binary.BigEndian.AppendUint32(msg, e.key)
	default:
		return nil
	}
	_, err := c.Write(msg)
	return err
}

func (c *rfbConn) release(sent []event) {
	held := map[uint32]bool{}
	var last event
	for _, e := range sent {
		switch e.kind {
		case pointer:
			last = e
		case keyDown:
			held[e.key] = true
		case keyUp:
			delete(held, e.key)
		}
	}
	for key := range held {
		c.send(event{kind: keyUp, key: key})
	}
	if last.mask != 0 {
		c.send(event{kind: pointer, x: last.x, y: last.y})
	}
}

// request asks for the whole screen.
func (c *rfbConn) request() error {
	c.covered = 0
	msg := []byte{3, 0, 0, 0, 0, 0}
	msg = binary.BigEndian.AppendUint16(msg, uint16(c.width))
	msg = binary.BigEndian.AppendUint16(msg, uint16(c.height))
	_, err := c.Write(msg)
	return err
}

// frame reads one complete screen, which can span several updates.
func (c *rfbConn) frame() (image.Image, error) {
	if err := c.request(); err != nil {
		return nil, err
	}
	for c.covered < c.width*c.height {
		if err := c.message(); err != nil {
			return nil, err
		}
	}
	return c.pix, nil
}

func (c *rfbConn) message() error {
	kind, err := c.r.ReadByte()
	if err != nil {
		return err
	}
	switch kind {
	case 0:
		return c.update()
	case 1: // Color map.
		var head [5]byte
		if _, err := io.ReadFull(c.r, head[:]); err != nil {
			return err
		}
		return c.skip(6 * int64(binary.BigEndian.Uint16(head[3:])))
	case 2: // Bell.
		return nil
	case 3: // Clipboard.
		if err := c.skip(3); err != nil {
			return err
		}
		n, err := c.u32()
		if err != nil {
			return err
		}
		return c.skip(int64(n))
	}
	return fmt.Errorf("unexpected screen message %d", kind)
}

func (c *rfbConn) update() error {
	var head [3]byte
	if _, err := io.ReadFull(c.r, head[:]); err != nil {
		return err
	}
	for range binary.BigEndian.Uint16(head[1:]) {
		if err := c.rectangle(); err != nil {
			return err
		}
	}
	return nil
}

func (c *rfbConn) rectangle() error {
	var r [12]byte
	if _, err := io.ReadFull(c.r, r[:]); err != nil {
		return err
	}
	w, h := binary.BigEndian.Uint16(r[4:]), binary.BigEndian.Uint16(r[6:])
	x, y := int(binary.BigEndian.Uint16(r[:])), int(binary.BigEndian.Uint16(r[2:]))
	switch encoding := int32(binary.BigEndian.Uint32(r[8:])); encoding {
	case encodingDesktopSize:
		if err := c.resize(w, h); err != nil {
			return err
		}
		return c.request()
	case encodingRaw:
		if x+int(w) > c.width || y+int(h) > c.height {
			return errors.New("screen update is out of bounds")
		}
		data := make([]byte, int(w)*int(h)*4)
		if _, err := io.ReadFull(c.r, data); err != nil {
			return err
		}
		for line := range int(h) {
			row := data[line*int(w)*4:][:int(w)*4]
			out := c.pix.Pix[c.pix.PixOffset(x, y+line):]
			for i := 0; i < len(row); i += 4 {
				out[i], out[i+1], out[i+2], out[i+3] = row[i+2], row[i+1], row[i], 255
			}
		}
		c.covered += int(w) * int(h)
		return nil
	default:
		return fmt.Errorf("unexpected screen encoding %d", encoding)
	}
}
