package vm

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jeremytondo/atelier/internal/rpc"
)

const (
	maxActions = 50
	maxText    = 2000
	maxWait    = 30.0
	// macOS drops presses that are shorter, or that land the moment the
	// pointer arrives.
	hold = 100 * time.Millisecond
	// A base64 screenshot must fit in the 1 MiB a fleet relay accepts.
	maxScreenshot = 700 << 10
)

type actionKind string

const (
	click       actionKind = "click"
	rightClick  actionKind = "right_click"
	doubleClick actionKind = "double_click"
	move        actionKind = "move"
	drag        actionKind = "drag"
	typeText    actionKind = "type"
	pressKey    actionKind = "key"
	wait        actionKind = "wait"
)

func (actionKind) JSONSchema() *rpc.Schema {
	return &rpc.Schema{Type: "string", Enum: []string{
		string(click), string(rightClick), string(doubleClick), string(move), string(drag), string(typeText), string(pressKey), string(wait)}}
}

type action struct {
	Kind    actionKind `json:"kind"`
	X       *int       `json:"x,omitempty" doc:"Screenshot pixel, for the pointer kinds."`
	Y       *int       `json:"y,omitempty"`
	ToX     *int       `json:"to_x,omitempty" doc:"Where a drag ends."`
	ToY     *int       `json:"to_y,omitempty"`
	Text    string     `json:"text,omitempty" doc:"For type: printable ASCII, tabs and newlines."`
	Key     string     `json:"key,omitempty" doc:"For key: such as return, escape, cmd+space or cmd+shift+g."`
	Seconds float64    `json:"seconds,omitempty" doc:"For wait, up to 30."`
}

const (
	keyShift   = 0xffe1
	keyOption  = 0xffe7
	keyCommand = 0xffe9
	keyReturn  = 0xff0d
	keyTab     = 0xff09
)

// The screen server takes Alt as Command and Meta as Option, and ignores Super.
var modifiers = map[string]uint32{"shift": keyShift, "ctrl": 0xffe3, "control": 0xffe3, "option": keyOption, "alt": keyOption, "cmd": keyCommand, "command": keyCommand}

var namedKeys = map[string]uint32{
	"return": keyReturn, "enter": keyReturn, "tab": keyTab, "escape": 0xff1b, "esc": 0xff1b, "space": ' ', "plus": '+',
	"backspace": 0xff08, "delete": 0xff08, "forward_delete": 0xffff,
	"left": 0xff51, "up": 0xff52, "right": 0xff53, "down": 0xff54,
	"home": 0xff50, "end": 0xff57, "page_up": 0xff55, "page_down": 0xff56,
	"f1": 0xffbe, "f2": 0xffbf, "f3": 0xffc0, "f4": 0xffc1, "f5": 0xffc2, "f6": 0xffc3,
	"f7": 0xffc4, "f8": 0xffc5, "f9": 0xffc6, "f10": 0xffc7, "f11": 0xffc8, "f12": 0xffc9,
}

// The screen server expects Shift itself, as well as the shifted character.
const shifted = `~!@#$%^&*()_+{}|:"<>?ABCDEFGHIJKLMNOPQRSTUVWXYZ`

// Unless Command is held, the screen server drops Shift or Option from a key
// that doesn't come as the character they type on a US keyboard. A space marks
// what it can't press: dead keys, and characters it finds on another key.
const (
	usKeys            = "`1234567890-=qwertyuiop[]\\asdfghjkl;'zxcvbnm,./"
	usShift           = "~!@#$%^&*()_+QWERTYUIOP{}|ASDFGHJKL:\"ZXCVBNM<>?"
	usOption          = " ¡™£¢∞ ¶•ªº–≠œ∑ ®†¥  øπ“‘«åß∂ƒ©˙∆˚¬…æΩ≈ç√∫ µ≤≥÷"
	usShiftWithOption = " ⁄€‹›ﬁﬂ‡°·‚— Œ„´‰ˇÁ¨ˆØ∏”’»ÅÍÎÏ˝ÓÔ\uf8ffÒÚÆ¸˛Ç◊ı˜Â¯˘¿"
)

// typed returns the key symbol of the character key types with those modifiers.
func typed(key byte, shift, option bool) (uint32, bool) {
	layout := usShift
	switch {
	case shift && option:
		layout = usShiftWithOption
	case option:
		layout = usOption
	}
	i := strings.IndexByte(usKeys, key)
	if i < 0 {
		return uint32(key), true // Already a shifted character.
	}
	r := []rune(layout)[i]
	if r > 0xff {
		return 0x01000000 | uint32(r), true
	}
	return uint32(r), r != ' '
}

// events turns actions into input, checking all of them before any is sent.
func events(actions []action) ([]event, error) {
	var out []event
	for i, a := range actions {
		more, problem := a.events()
		if problem != "" {
			return nil, rpc.Errorf(rpc.CodeBadRequest, "action %d (%s): %s. No input was sent", i+1, a.Kind, problem).WithField("actions")
		}
		out = append(out, more...)
	}
	return out, nil
}

func (a action) events() (out []event, problem string) {
	at := func(x, y int, mask uint8, after time.Duration) {
		out = append(out, event{kind: pointer, x: x, y: y, mask: mask, after: after})
	}
	valid := func(points ...*int) bool {
		for _, p := range points {
			if p == nil || *p < 0 || *p >= maxDimension {
				return false
			}
		}
		return true
	}
	press := func(key uint32, held ...uint32) {
		for _, m := range held {
			out = append(out, event{kind: keyDown, key: m, after: hold / 4})
		}
		out = append(out, event{kind: keyDown, key: key, after: hold / 4}, event{kind: keyUp, key: key, after: hold / 4})
		for i := range held {
			out = append(out, event{kind: keyUp, key: held[len(held)-1-i], after: hold / 4})
		}
	}
	const left, right = 1, 4
	switch a.Kind {
	case click, rightClick, doubleClick, move:
		if !valid(a.X, a.Y) {
			return nil, "needs x and y"
		}
		at(*a.X, *a.Y, 0, 2*hold)
		if a.Kind == move {
			return out, ""
		}
		button, times := uint8(left), 1
		if a.Kind == rightClick {
			button = right
		}
		if a.Kind == doubleClick {
			times = 2
		}
		for range times {
			at(*a.X, *a.Y, button, hold)
			at(*a.X, *a.Y, 0, hold)
		}
	case drag:
		if !valid(a.X, a.Y, a.ToX, a.ToY) {
			return nil, "needs x, y, to_x and to_y"
		}
		const steps = 12
		at(*a.X, *a.Y, 0, 2*hold)
		at(*a.X, *a.Y, left, 2*hold)
		for i := 1; i <= steps; i++ {
			at(*a.X+(*a.ToX-*a.X)*i/steps, *a.Y+(*a.ToY-*a.Y)*i/steps, left, hold/4)
		}
		at(*a.ToX, *a.ToY, left, 2*hold)
		at(*a.ToX, *a.ToY, 0, hold)
	case typeText:
		if a.Text == "" || len(a.Text) > maxText {
			return nil, "needs 1 to 2000 characters of text"
		}
		for _, r := range a.Text {
			switch {
			case r == '\n':
				press(keyReturn)
			case r == '\t':
				press(keyTab)
			case r < ' ' || r > '~':
				return nil, "can only type printable ASCII. Send other text to pbcopy with vm.exec, then press cmd+v"
			case strings.ContainsRune(shifted, r):
				press(uint32(r), keyShift)
			default:
				press(uint32(r))
			}
		}
	case pressKey:
		names := strings.Split(strings.ToLower(a.Key), "+")
		var held []uint32
		for _, name := range names[:len(names)-1] {
			m, ok := modifiers[name]
			if !ok {
				return nil, "unknown modifier " + name + ". Use cmd, shift, option or ctrl"
			}
			held = append(held, m)
		}
		last := names[len(names)-1]
		key, ok := namedKeys[last]
		if !ok {
			if len(last) != 1 || last[0] <= ' ' || last[0] > '~' {
				return nil, "unknown key " + last + ". Use one character or a name such as return, escape, tab, delete, left, page_down or f5"
			}
			key = uint32(last[0])
			shift, option := slices.Contains(held, keyShift), slices.Contains(held, keyOption)
			if (shift || option) && !slices.Contains(held, keyCommand) {
				if key, ok = typed(last[0], shift, option); !ok {
					return nil, "Screen Sharing can't press " + a.Key
				}
			}
		}
		press(key, held...)
	case wait:
		if a.Seconds <= 0 || a.Seconds > maxWait {
			return nil, "needs seconds, up to 30"
		}
		out = append(out, event{after: time.Duration(a.Seconds * float64(time.Second))})
	}
	return out, ""
}

type screenshot struct {
	JPEG   []byte `json:"jpeg" doc:"Base64 JPEG. Its pixels are the coordinates vm.input takes."`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

func encode(img image.Image) (*screenshot, error) {
	var buf bytes.Buffer
	for quality := 80; ; quality -= 20 {
		buf.Reset()
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
			return nil, err
		}
		if buf.Len() <= maxScreenshot {
			return &screenshot{JPEG: buf.Bytes(), Width: img.Bounds().Dx(), Height: img.Bounds().Dy()}, nil
		}
		if quality <= 20 {
			return nil, rpc.NewError(rpc.CodeUnavailable, "any input was sent, but the screenshot is too large to return. Lower the VM's display resolution")
		}
	}
}

// screen is a VM's one connection to its Screen Sharing. The guest announces
// every connect and disconnect with a notice that takes the keyboard focus and
// closes open menus, so the connection stays open between calls.
type screen struct {
	mu   sync.Mutex // Two callers at once would interleave their clicks.
	conn *rfbConn
	gone bool // Dropped, so a connection opened now would never be closed.
}

func (m *manager) screen(name string) *screen {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.screens[name]
	if s == nil {
		s = new(screen)
		m.screens[name] = s
	}
	return s
}

func (s *screen) hangUp() {
	if s.conn != nil {
		s.conn.Close()
		s.conn = nil
	}
}

// ready makes sure a connection works, replacing one that has died.
func (s *screen) ready(ctx context.Context, dial dialer, ip string) error {
	if s.conn != nil {
		if _, err := s.conn.frame(ctx); err == nil {
			return nil
		}
		s.hangUp()
	}
	conn, err := connect(ctx, dial, ip)
	if err != nil {
		return err
	}
	s.conn = conn
	// Input that arrives before the first frame can be lost.
	if _, err := conn.frame(ctx); err != nil {
		s.hangUp()
		return err
	}
	return nil
}

// dropScreen closes the connection to a VM that is going away, once any call
// that is using it ends. The caller doesn't wait for that.
func (m *manager) dropScreen(name string) {
	m.mu.Lock()
	s := m.screens[name]
	delete(m.screens, name)
	m.mu.Unlock()
	if s == nil {
		return
	}
	go func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.gone = true
		s.hangUp()
	}()
}

// use drives a running VM's screen.
func (m *manager) use(ctx context.Context, name string, events []event, capture bool) (*screenshot, error) {
	if err := m.awake(ctx, name); err != nil {
		return nil, err
	}
	ip, err := m.run(ctx, "ip", name)
	if err != nil {
		return nil, err
	}
	s := m.screen(name)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.gone {
		return nil, rpc.Errorf(rpc.CodeUnavailable, "%s is stopping. No input was sent", name).WithField("vm")
	}
	if err := s.ready(ctx, m.dial, ip); err != nil {
		return nil, rpc.Errorf(rpc.CodeUnavailable, "could not open the VM's screen, and no input was sent. Screen Sharing must stay on in the guest: %v", err)
	}
	if err := s.conn.contains(events); err != nil {
		return nil, err
	}
	img, err := s.conn.drive(ctx, events, capture)
	if err != nil {
		s.hangUp()
		return nil, err
	}
	if img == nil {
		return nil, nil
	}
	return encode(img)
}
