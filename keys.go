package main

import (
	"fmt"
	"regexp"
	"strings"
)

// Linux evdev keycodes (linux/input-event-codes.h). Only the subset a
// keyboard remapper plausibly needs to name in a config file.
const (
	KeyEsc        = 1
	Key1          = 2
	Key2          = 3
	Key3          = 4
	Key4          = 5
	Key5          = 6
	Key6          = 7
	Key7          = 8
	Key8          = 9
	Key9          = 10
	Key0          = 11
	KeyMinus      = 12
	KeyEqual      = 13
	KeyBackspace  = 14
	KeyTab        = 15
	KeyQ          = 16
	KeyW          = 17
	KeyE          = 18
	KeyR          = 19
	KeyT          = 20
	KeyY          = 21
	KeyU          = 22
	KeyI          = 23
	KeyO          = 24
	KeyP          = 25
	KeyLeftBrace  = 26
	KeyRightBrace = 27
	KeyEnter      = 28
	KeyLeftCtrl   = 29
	KeyA          = 30
	KeyS          = 31
	KeyD          = 32
	KeyF          = 33
	KeyG          = 34
	KeyH          = 35
	KeyJ          = 36
	KeyK          = 37
	KeyL          = 38
	KeySemicolon  = 39
	KeyApostrophe = 40
	KeyGrave      = 41
	KeyLeftShift  = 42
	KeyBackslash  = 43
	KeyZ          = 44
	KeyX          = 45
	KeyC          = 46
	KeyV          = 47
	KeyB          = 48
	KeyN          = 49
	KeyM          = 50
	KeyComma      = 51
	KeyDot        = 52
	KeySlash      = 53
	KeyRightShift = 54
	KeyKPAsterisk = 55
	KeyLeftAlt    = 56
	KeySpace      = 57
	KeyCapslock   = 58
	KeyF1         = 59
	KeyF2         = 60
	KeyF3         = 61
	KeyF4         = 62
	KeyF5         = 63
	KeyF6         = 64
	KeyF7         = 65
	KeyF8         = 66
	KeyF9         = 67
	KeyF10        = 68
	KeyNumlock    = 69
	KeyScrollock  = 70
	KeyKP7        = 71
	KeyKP8        = 72
	KeyKP9        = 73
	KeyKPMinus    = 74
	KeyKP4        = 75
	KeyKP5        = 76
	KeyKP6        = 77
	KeyKPPlus     = 78
	KeyKP1        = 79
	KeyKP2        = 80
	KeyKP3        = 81
	KeyKP0        = 82
	KeyKPDot      = 83
	KeyF11        = 87
	KeyF12        = 88
	KeyKPEnter    = 96
	KeyRightCtrl  = 97
	KeyKPSlash    = 98
	KeyRightAlt   = 100
	KeyHome       = 102
	KeyUp         = 103
	KeyPageUp     = 104
	KeyLeft       = 105
	KeyRight      = 106
	KeyEnd        = 107
	KeyDown       = 108
	KeyPageDown   = 109
	KeyInsert     = 110
	KeyDelete     = 111
	KeyLeftMeta   = 125
	KeyRightMeta  = 126
	KeyF13        = 183
	KeyF14        = 184
	KeyF15        = 185
	KeyF16        = 186
	KeyF17        = 187
	KeyF18        = 188
	KeyF19        = 189
	KeyF20        = 190
	KeyF21        = 191
	KeyF22        = 192
	KeyF23        = 193
	KeyF24        = 194

	BtnLeft   = 0x110
	BtnRight  = 0x111
	BtnMiddle = 0x112
	BtnSide   = 0x113
	BtnExtra  = 0x114

	RelX     = 0x00
	RelY     = 0x01
	RelWheel = 0x08
)

// keyByName holds every nameable key token, keyed by its uppercase form
// (exactly how xkeysnail's K() derives it: exp.upper() after stripping
// modifier prefixes). Both "Key_1"-style and "KEY_1"-style spellings used
// throughout kinto.py collapse to the same "KEY_1" token here.
var keyByName = map[string]uint16{
	"ESC":   KeyEsc,
	"KEY_1": Key1, "KEY_2": Key2, "KEY_3": Key3, "KEY_4": Key4, "KEY_5": Key5,
	"KEY_6": Key6, "KEY_7": Key7, "KEY_8": Key8, "KEY_9": Key9, "KEY_0": Key0,
	"MINUS": KeyMinus, "EQUAL": KeyEqual, "BACKSPACE": KeyBackspace, "TAB": KeyTab,
	"Q": KeyQ, "W": KeyW, "E": KeyE, "R": KeyR, "T": KeyT, "Y": KeyY, "U": KeyU,
	"I": KeyI, "O": KeyO, "P": KeyP,
	"LEFT_BRACE": KeyLeftBrace, "RIGHT_BRACE": KeyRightBrace, "ENTER": KeyEnter,
	"A": KeyA, "S": KeyS, "D": KeyD, "F": KeyF, "G": KeyG, "H": KeyH, "J": KeyJ,
	"K": KeyK, "L": KeyL,
	"SEMICOLON": KeySemicolon, "APOSTROPHE": KeyApostrophe, "GRAVE": KeyGrave,
	"BACKSLASH": KeyBackslash,
	"Z":         KeyZ, "X": KeyX, "C": KeyC, "V": KeyV, "B": KeyB, "N": KeyN, "M": KeyM,
	"COMMA": KeyComma, "DOT": KeyDot, "SLASH": KeySlash,
	"KPASTERISK": KeyKPAsterisk, "SPACE": KeySpace, "CAPSLOCK": KeyCapslock,
	"F1": KeyF1, "F2": KeyF2, "F3": KeyF3, "F4": KeyF4, "F5": KeyF5, "F6": KeyF6,
	"F7": KeyF7, "F8": KeyF8, "F9": KeyF9, "F10": KeyF10, "F11": KeyF11, "F12": KeyF12,
	"F13": KeyF13, "F14": KeyF14, "F15": KeyF15, "F16": KeyF16, "F17": KeyF17,
	"F18": KeyF18, "F19": KeyF19, "F20": KeyF20, "F21": KeyF21, "F22": KeyF22,
	"F23": KeyF23, "F24": KeyF24,
	"NUMLOCK": KeyNumlock, "SCROLLLOCK": KeyScrollock,
	"KP7": KeyKP7, "KP8": KeyKP8, "KP9": KeyKP9, "KPMINUS": KeyKPMinus,
	"KP4": KeyKP4, "KP5": KeyKP5, "KP6": KeyKP6, "KPPLUS": KeyKPPlus,
	"KP1": KeyKP1, "KP2": KeyKP2, "KP3": KeyKP3, "KP0": KeyKP0, "KPDOT": KeyKPDot,
	"KPENTER": KeyKPEnter, "KPSLASH": KeyKPSlash,
	"HOME": KeyHome, "UP": KeyUp, "PAGE_UP": KeyPageUp, "LEFT": KeyLeft,
	"RIGHT": KeyRight, "END": KeyEnd, "DOWN": KeyDown, "PAGE_DOWN": KeyPageDown,
	"INSERT": KeyInsert, "DELETE": KeyDelete,
	// Modifier keys themselves, nameable so they can appear as plain
	// passthrough/uinput-registration targets.
	"LEFT_CTRL": KeyLeftCtrl, "RIGHT_CTRL": KeyRightCtrl,
	"LEFT_ALT": KeyLeftAlt, "RIGHT_ALT": KeyRightAlt,
	"LEFT_SHIFT": KeyLeftShift, "RIGHT_SHIFT": KeyRightShift,
	"LEFT_META": KeyLeftMeta, "RIGHT_META": KeyRightMeta,
}

var keyName = func() map[uint16]string {
	m := make(map[uint16]string, len(keyByName))
	for name, code := range keyByName {
		m[code] = name
	}
	return m
}()

// Mod is a bitmask over the eight L/R-specific modifier keys.
type Mod uint16

const (
	ModLCtrl Mod = 1 << iota
	ModRCtrl
	ModLAlt
	ModRAlt
	ModLShift
	ModRShift
	ModLSuper
	ModRSuper

	ModNone Mod = 0
)

const (
	FamilyCtrl  = ModLCtrl | ModRCtrl
	FamilyAlt   = ModLAlt | ModRAlt
	FamilyShift = ModLShift | ModRShift
	FamilySuper = ModLSuper | ModRSuper
)

// modKeycode maps each single modifier bit to its evdev keycode.
var modKeycode = map[Mod]uint16{
	ModLCtrl:  KeyLeftCtrl,
	ModRCtrl:  KeyRightCtrl,
	ModLAlt:   KeyLeftAlt,
	ModRAlt:   KeyRightAlt,
	ModLShift: KeyLeftShift,
	ModRShift: KeyRightShift,
	ModLSuper: KeyLeftMeta,
	ModRSuper: KeyRightMeta,
}

// keycodeMod is the reverse of modKeycode, used to recognize a physical
// key event as a modifier transition.
var keycodeMod = func() map[uint16]Mod {
	m := make(map[uint16]Mod, len(modKeycode))
	for mod, code := range modKeycode {
		m[code] = mod
	}
	return m
}()

// ModReq is one modifier requirement parsed out of a combo string: either
// an exact L/R-specific bit (generic=false, bits has exactly one bit set),
// or a generic family (generic=true, bits is the family's L|R bitmask) that
// xkeysnail resolves against whatever side happens to be held/available.
type ModReq struct {
	bits    Mod
	generic bool
}

// defaultBit returns the concrete key this requirement presses when
// nothing currently satisfies it: the exact bit if specified, or the
// left-hand member of the family if generic. xkeysnail's equivalent
// (Modifier.get_key(), backed by Python set-iteration order) picks the
// same "left-hand by convention" side for every family except CONTROL,
// where CPython's small-int hashing happens to yield RIGHT_CTRL first -
// an implementation accident, not an intentional design choice, and
// invisible to every application since L/R-Ctrl are semantically
// identical. We always pick the left-hand side for consistency.
func (r ModReq) defaultBit() Mod {
	if !r.generic {
		return r.bits
	}
	switch r.bits {
	case FamilyCtrl:
		return ModLCtrl
	case FamilyAlt:
		return ModLAlt
	case FamilyShift:
		return ModLShift
	case FamilySuper:
		return ModLSuper
	}
	return 0
}

// satisfiedBy reports whether the currently-held modifier set already
// covers this requirement.
func (r ModReq) satisfiedBy(held Mod) bool {
	return held&r.bits != 0
}

var modifierPrefix = regexp.MustCompile(`(?i)^(LC|LCtrl|RC|RCtrl|C|Ctrl|LM|LAlt|RM|RAlt|M|Alt|LShift|RShift|Shift|LSuper|LWin|RSuper|RWin|Super|Win)-`)

func modReqFromPrefix(p string) ModReq {
	switch strings.ToLower(p) {
	case "lc", "lctrl":
		return ModReq{bits: ModLCtrl}
	case "rc", "rctrl":
		return ModReq{bits: ModRCtrl}
	case "c", "ctrl":
		return ModReq{bits: FamilyCtrl, generic: true}
	case "lm", "lalt":
		return ModReq{bits: ModLAlt}
	case "rm", "ralt":
		return ModReq{bits: ModRAlt}
	case "m", "alt":
		return ModReq{bits: FamilyAlt, generic: true}
	case "lshift":
		return ModReq{bits: ModLShift}
	case "rshift":
		return ModReq{bits: ModRShift}
	case "shift":
		return ModReq{bits: FamilyShift, generic: true}
	case "lsuper", "lwin":
		return ModReq{bits: ModLSuper}
	case "rsuper", "rwin":
		return ModReq{bits: ModRSuper}
	case "super", "win":
		return ModReq{bits: FamilySuper, generic: true}
	}
	panic("unreachable modifier prefix: " + p)
}

// ParseCombo parses a combo string in xkeysnail's exact grammar, e.g.
// "Super-KEY_2", "LC-Key_1", "C-Page_Up", "Alt-Tab". Modifier prefixes are
// consumed left to right; repeated prefixes are harmless (bitmask OR is
// idempotent), matching how kinto.py's own "Super-Super-o" typo behaves.
func ParseCombo(s string) (reqs []ModReq, key uint16, err error) {
	rest := s
	for {
		m := modifierPrefix.FindStringSubmatch(rest)
		if m == nil {
			break
		}
		reqs = append(reqs, modReqFromPrefix(m[1]))
		rest = rest[len(m[0]):]
	}
	name := strings.ToUpper(rest)
	code, ok := keyByName[name]
	if !ok {
		return nil, 0, fmt.Errorf("unknown key name %q (from combo %q)", rest, s)
	}
	return reqs, code, nil
}
