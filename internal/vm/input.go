package vm

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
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
	keyShift  = 0xffe1
	keyReturn = 0xff0d
	keyTab    = 0xff09
)

// The screen server takes Alt as Command and Meta as Option, and ignores Super.
var modifiers = map[string]uint32{"shift": keyShift, "ctrl": 0xffe3, "control": 0xffe3, "option": 0xffe7, "alt": 0xffe7, "cmd": 0xffe9, "command": 0xffe9}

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
		if buf.Len() <= maxScreenshot || quality <= 20 {
			break
		}
	}
	return &screenshot{JPEG: buf.Bytes(), Width: img.Bounds().Dx(), Height: img.Bounds().Dy()}, nil
}

// use drives a running VM's screen. Two callers at once would interleave
// their clicks, so they take turns.
func (m *manager) use(ctx context.Context, name string, events []event, capture bool) (*screenshot, error) {
	if err := m.awake(ctx, name); err != nil {
		return nil, err
	}
	m.mu.Lock()
	lock := m.screens[name]
	if lock == nil {
		lock = new(sync.Mutex)
		m.screens[name] = lock
	}
	m.mu.Unlock()
	lock.Lock()
	defer lock.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	img, err := drive(ctx, m.screenURL(name), events, capture)
	if err != nil || img == nil {
		return nil, err
	}
	return encode(img)
}
