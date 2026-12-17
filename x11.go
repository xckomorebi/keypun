package main

import (
	"strings"

	"github.com/BurntSushi/xgb"
	"github.com/BurntSushi/xgb/xproto"
)

// X11 is a thin pure-Go (no cgo) connection used solely to answer "what's
// the WM_CLASS of the focused window", the one piece of X11-specific
// plumbing the per-app conditional keymaps need.
type X11 struct {
	conn *xgb.Conn
}

func NewX11() (*X11, error) {
	conn, err := xgb.NewConn()
	if err != nil {
		return nil, err
	}
	return &X11{conn: conn}, nil
}

func (x *X11) Close() {
	x.conn.Close()
}

// ActiveWindowClasses returns the focused window's WM_CLASS "class" part as
// a single candidate.
func (x *X11) ActiveWindowClasses() []string {
	cls := x.activeWindowClass()
	if cls == "" {
		return nil
	}
	return []string{cls}
}

// activeWindowClass returns the focused window's WM_CLASS "class" part
// (the second, more general of WM_CLASS's two null-terminated strings),
// walking up the window tree when a window lacks the property or is a
// Java AWT/Swing focus-proxy shim - the same workaround xkeysnail's
// get_active_window_wm_class / get_class_name apply. Returns "" if no
// ancestor carries a usable WM_CLASS.
func (x *X11) activeWindowClass() string {
	focus, err := xproto.GetInputFocus(x.conn).Reply()
	if err != nil || focus == nil {
		return ""
	}
	return x.classOf(focus.Focus, 0)
}

const maxWindowTreeDepth = 20

func (x *X11) classOf(win xproto.Window, depth int) string {
	if win == 0 || depth > maxWindowTreeDepth {
		return ""
	}

	prop, err := xproto.GetProperty(x.conn, false, win, xproto.AtomWmClass, xproto.AtomString, 0, 64).Reply()
	if err == nil && prop != nil && prop.ValueLen > 0 {
		parts := strings.Split(string(prop.Value), "\x00")
		if len(parts) >= 2 && parts[1] != "" && !strings.Contains(parts[1], "FocusProxy") {
			return parts[1]
		}
	}

	tree, err := xproto.QueryTree(x.conn, win).Reply()
	if err != nil || tree == nil || tree.Parent == 0 || tree.Parent == win {
		return ""
	}
	return x.classOf(tree.Parent, depth+1)
}
