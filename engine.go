package main

import (
	"log"
	"os/exec"
	"strings"
	"sync"
)

const (
	actRelease int32 = 0
	actPress   int32 = 1
	actRepeat  int32 = 2
)

// Engine reproduces xkeysnail's transform loop: per keypress, compute the
// focused window's WM_CLASS, walk layers whose condition matches in
// registration order, and execute the first one that defines this exact
// modifier+key combo - falling through to a real passthrough if nothing
// matches. kinto.py never uses nested/mode-map keymaps (every mapping
// value is a combo, macro, exec, or pass_through_key), so unlike
// xkeysnail's transform_key this engine has no _mode_maps machinery: every
// event is always evaluated at "top level".
type Engine struct {
	// layersMu guards layers, which SetLayers swaps in wholesale on a
	// config hot-reload while transformKey may be reading it concurrently
	// from a device's read loop goroutine.
	layersMu sync.RWMutex
	layers   []Layer

	output  *UinputDevice
	windows WindowClassSource

	// physHeld mirrors xkeysnail's transform-side _pressed_modifier_keys:
	// which physical modifiers are down, used only for matching the
	// trigger side of a combo.
	physHeld Mod

	// outputHeld mirrors output.py's _pressed_modifier_keys: which
	// modifier keys are currently held *on the synthesized output*. It
	// can diverge from physHeld whenever a remap substitutes a different
	// modifier (e.g. Super-c -> Ctrl-c presses a synthetic Ctrl the user
	// never touched).
	outputHeld Mod

	// heldPassthrough tracks non-modifier keys currently forwarded with
	// real hold semantics (an unmatched key, or an explicit
	// "passthrough" action), so their eventual physical release gets
	// forwarded too. A combo that resolved to a synchronous tap is never
	// added here - send_combo already released it, so a later physical
	// release of that key is simply dropped, matching is_pressed(key) in
	// xkeysnail's on_key.
	heldPassthrough map[uint16]bool

	Verbose bool
}

func NewEngine(cfg *Config, output *UinputDevice, windows WindowClassSource) *Engine {
	return &Engine{
		layers:          cfg.Layers,
		output:          output,
		windows:         windows,
		heldPassthrough: make(map[uint16]bool),
	}
}

// HandleEvent processes one raw (keycode, action) pair from a grabbed
// input device. action follows evdev's own EV_KEY values: 0=release,
// 1=press, 2=repeat.
func (e *Engine) HandleEvent(code uint16, action int32) {
	if bit, ok := keycodeMod[code]; ok {
		e.handleModifierEvent(bit, code, action)
		return
	}

	if action == actRelease {
		if e.heldPassthrough[code] {
			e.output.SendKeyAction(code, action)
			delete(e.heldPassthrough, code)
		}
		return
	}

	e.transformKey(code, action)
}

// handleModifierEvent forwards a physical modifier key 1:1 (modifier keys
// always pass through) and, for every modifier except Shift, replays the
// same action to every other output-held modifier - the mechanism that
// cleans up a "stuck" synthetic modifier (e.g. the Ctrl that Super-c ->
// Ctrl-c pressed and never explicitly released) as soon as the triggering
// physical modifier itself transitions. Shift is excluded because it
// transitions on nearly every capital letter, and cascading a full
// reconciliation on each one is both wasteful and unnecessary - Shift
// itself is never the "missing" modifier substituted by any rule in this
// config's target combos in a way that would leak.
func (e *Engine) handleModifierEvent(bit Mod, code uint16, action int32) {
	snapshot := e.outputHeld

	if action == actRelease {
		e.physHeld &^= bit
	} else {
		e.physHeld |= bit
	}

	e.output.SendKeyAction(code, action)
	if action == actRelease {
		e.outputHeld &^= bit
	} else {
		e.outputHeld |= bit
	}

	if bit == ModLShift || bit == ModRShift {
		return
	}
	for _, b := range splitFamily(snapshot) {
		if b == bit {
			continue
		}
		e.output.SendKeyAction(modKeycode[b], action)
		if action == actRelease {
			e.outputHeld &^= b
		} else {
			e.outputHeld |= b
		}
	}
}

// SetLayers atomically swaps the layer set the engine matches against,
// used to apply a config hot-reload without disturbing in-flight modifier
// state (physHeld/outputHeld/heldPassthrough survive the swap).
func (e *Engine) SetLayers(layers []Layer) {
	e.layersMu.Lock()
	e.layers = layers
	e.layersMu.Unlock()
}

func (e *Engine) transformKey(code uint16, action int32) {
	classes := e.windows.ActiveWindowClasses()
	combo := Combo{Mods: e.physHeld, Key: code}

	e.layersMu.RLock()
	defer e.layersMu.RUnlock()

	var activeLayers []string
	for i := range e.layers {
		layer := &e.layers[i]
		if !layer.matches(classes...) {
			continue
		}
		activeLayers = append(activeLayers, layer.Name)
		act, ok := layer.Map[combo]
		if !ok {
			continue
		}
		if e.Verbose {
			log.Printf("window classes [%s] | layers=%s | %s -> matched %q", strings.Join(classes, ", "), strings.Join(activeLayers, ", "), comboString(combo), layer.Name)
		}
		e.executeAction(act, code, action)
		return
	}

	if e.Verbose {
		log.Printf("window classes [%s] | layers=%s | %s -> passthrough", strings.Join(classes, ", "), strings.Join(activeLayers, ", "), comboString(combo))
	}
	e.output.SendKeyAction(code, action)
	e.heldPassthrough[code] = true
}

func (e *Engine) executeAction(act Action, physicalCode uint16, action int32) {
	switch act.Kind {
	case ActPassthrough:
		e.output.SendKeyAction(physicalCode, action)
		e.heldPassthrough[physicalCode] = true
	case ActTap:
		e.sendCombo(act.Taps[0])
	case ActMacro:
		for _, tap := range act.Taps {
			e.sendCombo(tap)
		}
	case ActExec:
		// Only fire on the initial keydown - unlike ActTap/ActMacro, exec
		// must not re-run on every auto-repeat tick while the combo is
		// held, or holding the hotkey a beat too long spawns a pile of
		// concurrent processes.
		if action == actPress {
			runExec(act.Exec)
		}
	}
}

// sendCombo synthesizes a target combo as a synchronous tap, mirroring
// xkeysnail's send_combo: release whichever currently-held output
// modifiers the target doesn't need, press whichever it needs that isn't
// already held, tap the key, then restore (re-press) the modifiers that
// were released - but never release the modifiers freshly pressed for
// this tap, which is what lets them stay logically "held" across repeated
// taps (e.g. auto-repeating Super-c -> Ctrl-c keeps Ctrl down between taps)
// until handleModifierEvent's cleanup cascade clears them out.
func (e *Engine) sendCombo(target TargetCombo) {
	requiredCoverage := Mod(0)
	for _, r := range target.Reqs {
		requiredCoverage |= r.bits
	}
	extra := e.outputHeld &^ requiredCoverage

	var missing []ModReq
	for _, r := range target.Reqs {
		if !r.satisfiedBy(e.outputHeld) {
			missing = append(missing, r)
		}
	}

	released := splitFamily(extra)
	for _, bit := range released {
		e.output.SendKeyAction(modKeycode[bit], actRelease)
		e.outputHeld &^= bit
	}

	for _, r := range missing {
		bit := r.defaultBit()
		e.output.SendKeyAction(modKeycode[bit], actPress)
		e.outputHeld |= bit
	}

	e.output.SendKeyAction(target.Key, actPress)
	e.output.SendKeyAction(target.Key, actRelease)

	for i := len(released) - 1; i >= 0; i-- {
		bit := released[i]
		e.output.SendKeyAction(modKeycode[bit], actPress)
		e.outputHeld |= bit
	}
}

func runExec(cmd []string) {
	if len(cmd) == 0 {
		return
	}
	c := exec.Command(cmd[0], cmd[1:]...)
	if err := c.Start(); err != nil {
		log.Printf("exec %v: %v", cmd, err)
		return
	}
	go c.Wait()
}

func comboString(c Combo) string {
	var parts []string
	for _, b := range splitFamily(c.Mods) {
		parts = append(parts, modBitName[b])
	}
	parts = append(parts, keyName[c.Key])
	return strings.Join(parts, "-")
}

var modBitName = map[Mod]string{
	ModLCtrl: "LC", ModRCtrl: "RC",
	ModLAlt: "LM", ModRAlt: "RM",
	ModLShift: "LShift", ModRShift: "RShift",
	ModLSuper: "LSuper", ModRSuper: "RSuper",
}
