package mactest

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"
)

// Fixed read-only guest probe, no Apple Events. CoreGraphics enumerates
// front to back. Report only this process's geometry and whether another
// window covers the menu. Never return other applications' names or text.
const menuProbe = `ObjC.import('CoreGraphics');
function run(argv) {
 var pid = Number(argv[0]);
 var ref = $.CGWindowListCopyWindowInfo(1, 0);
 var arr = ObjC.deepUnwrap(ObjC.castRefToObject(ref));
 var out = [];
 for (var i = 0; i < arr.length; i++) {
  var w = arr[i];
  if (w.kCGWindowOwnerPID !== pid) continue;
  var b = w.kCGWindowBounds || {};
  var covered = false;
  if (w.kCGWindowLayer === 101) {
   for (var j = 0; j < i; j++) {
    var front = arr[j], f = front.kCGWindowBounds;
    if (front.kCGWindowAlpha === 0) continue;
    if (!f || (f.X < b.X+b.Width && b.X < f.X+f.Width &&
               f.Y < b.Y+b.Height && b.Y < f.Y+f.Height)) covered = true;
   }
  }
  out.push({n:w.kCGWindowNumber, layer:w.kCGWindowLayer, x:b.X, y:b.Y,
   w:b.Width, h:b.Height, alpha:w.kCGWindowAlpha, clear:!covered,
   onscreen:w.kCGWindowIsOnscreen===true || w.kCGWindowIsOnscreen===1,
   owner:w.kCGWindowOwnerPID});
 }
 return JSON.stringify({ok:true,total:arr.length,windows:out});
}`

type menuWindow struct {
	N, Layer, Owner   int
	X, Y, W, H, Alpha float64
	Onscreen, Clear   bool
}

func (a *application) windows(ctx context.Context) ([]menuWindow, bool) {
	out, ok := a.guest(ctx, "/usr/bin/osascript", "-l", "JavaScript", "-e", menuProbe, strconv.Itoa(a.PID))
	var d struct {
		OK      bool
		Total   int
		Windows []menuWindow
	}
	if !ok || json.Unmarshal([]byte(out), &d) != nil || !d.OK || d.Total <= 0 || d.Windows == nil || len(d.Windows) > d.Total {
		return nil, false
	}
	for _, w := range d.Windows {
		if w.Owner != a.PID || w.N <= 0 {
			return nil, false
		}
	}
	return d.Windows, true
}

// A missing menu is a valid observation during open and dismissal.
// Multiple menus or a partially hidden menu cannot authorize a click.
func observedMenu(windows []menuWindow) (*menuWindow, bool) {
	var menu *menuWindow
	for _, w := range windows {
		if w.Layer != 101 {
			continue
		}
		if menu != nil || !w.Onscreen || !w.Clear || w.Alpha != 1 || w.X < 0 || w.Y < 0 || w.W <= 0 || w.H <= 0 || w.X+w.W > 1440 || w.Y+w.H > 900 {
			return nil, false
		}
		menu = &w
	}
	return menu, true
}

func (a *application) openMenu(ctx context.Context, text string) bool {
	if a.menu != nil || !a.seedClipboard(ctx) {
		return false
	}
	before, ok := a.windows(ctx)
	if !ok {
		return false
	}
	if m, valid := observedMenu(before); !valid || m != nil || !a.running(ctx, false) {
		return false
	}
	// A single scoped dispatch can time out after opening the menu. Only
	// an explicit dispatch receipt permits checking for the new window.
	reply, code := a.peekReply(ctx, "menubar", "click", text, "--pid", strconv.Itoa(a.PID), "--foreground")
	if !reply.openDispatched(code, a.process) {
		return false
	}
	m := a.waitMenu(ctx)
	if m == nil {
		return false
	}
	for _, w := range before {
		if w.N == m.N {
			return false
		}
	}
	if !a.running(ctx, false) {
		return false
	}
	a.menu = m
	return true
}

// Only a valid observation of absence allows another read. Ambiguity,
// occlusion, identity changes and probe failures stop the action.
func (a *application) waitMenu(ctx context.Context) *menuWindow {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	for {
		windows, ok := a.windows(ctx)
		m, valid := observedMenu(windows)
		if !ok || !valid || ctx.Err() != nil {
			return nil
		}
		if m != nil {
			return m
		}
		if !a.running(ctx, false) {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (a *application) sameMenu(ctx context.Context) bool {
	windows, ok := a.windows(ctx)
	m, valid := observedMenu(windows)
	return ok && valid && m != nil && a.menu != nil && *m == *a.menu
}

func (a *application) menuItem(ctx context.Context, s step) bool {
	m := a.menu
	if m == nil || !a.sameMenu(ctx) {
		return false
	}
	var d struct {
		Elements []element `json:"ui_elements"`
	}
	if a.see(ctx, &d, m.N, true) == 0 {
		return false
	}
	point := ""
	for _, e := range d.Elements {
		if e.Description != "ocr" || e.Label != s.Text {
			continue
		}
		b := e.Bounds
		if point != "" || b.Width <= 0 || b.Height <= 0 || b.X < m.X || b.Y < m.Y || b.X+b.Width > m.X+m.W || b.Y+b.Height > m.Y+m.H {
			return false
		}
		x, y := int(b.X+b.Width/2), int(b.Y+b.Height/2)
		if float64(x) < b.X || float64(y) < b.Y {
			return false
		}
		point = fmt.Sprintf("%d,%d", x, y)
	}
	if point == "" || (a.path != "" && !a.seedIntact(ctx)) || !a.running(ctx, false) || !a.sameMenu(ctx) {
		return false
	}
	if s.Op == "expect_menu" {
		return true
	}
	if !a.peekTarget(ctx, nil, &a.process, m.N, "click", "--at", point, "--global", "--foreground") {
		return false
	}
	if !poll(ctx, 4*time.Second, func(ctx context.Context) bool {
		windows, ok := a.windows(ctx)
		if !ok {
			return false
		}
		for _, w := range windows {
			if w.N == m.N || w.Layer == 101 {
				return false
			}
		}
		return true
	}) || !a.running(ctx, false) {
		return false
	}
	a.menu = nil
	return true
}
