package main

import (
	"fmt"
	"log"
)

// WindowClassSource reports identifier candidates for the currently focused
// window. A candidate is matched case-insensitively against each layer's
// match/exclude regexps (see Layer.matches). Returning multiple candidates
// lets backends surface several names for the same window - e.g. KWin's
// Wayland resourceName ("konsole") and resourceClass ("org.kde.konsole") -
// so existing X11 WM_CLASS-based keymaps keep matching on Wayland.
type WindowClassSource interface {
	ActiveWindowClasses() []string
	Close()
}

// openWindowSource selects a window-class backend. "auto" prefers KWin
// (Wayland, or KWin on X11) and falls back to X11.
func openWindowSource(backend string) (WindowClassSource, error) {
	switch backend {
	case "x11":
		src, err := NewX11()
		if err != nil {
			return nil, fmt.Errorf("X11 window backend: %w", err)
		}
		log.Printf("window backend: X11")
		return src, nil

	case "kwin":
		src, err := NewKWinWayland()
		if err != nil {
			return nil, fmt.Errorf("KWin window backend: %w", err)
		}
		log.Printf("window backend: KWin")
		return src, nil

	case "auto":
		src, kwinErr := NewKWinWayland()
		if kwinErr == nil {
			log.Printf("window backend: KWin")
			return src, nil
		}
		log.Printf("KWin window backend unavailable (%v); trying X11", kwinErr)

		src, x11Err := NewX11()
		if x11Err == nil {
			log.Printf("window backend: X11")
			return src, nil
		}
		return nil, fmt.Errorf("no usable window backend: KWin: %v; X11: %v", kwinErr, x11Err)

	default:
		return nil, fmt.Errorf("unknown -window-backend %q (want auto, kwin, or x11)", backend)
	}
}
