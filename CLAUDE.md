# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

keypun is a standalone Go daemon that replaces `xkeysnail` (a Python/X11
key-remapping daemon, now broken and unmaintained) while reproducing its
exact per-application conditional remapping semantics. It grabs keyboard
input devices via evdev, looks up the focused window's class/app_id (via
raw X11/xgb on X11, or a KWin script over the session D-Bus on KWin
Wayland), remaps keys according to `keymap.toml`, and re-emits the result
through a synthesized `/dev/uinput` device.

`keymap.toml` is a straight transliteration of every rule in
`~/.config/kinto/kinto.py` (not part of this repo), in the same order —
layer order is priority order, so preserving it is load-bearing.

## Commands

```sh
go build ./...          # compile
go vet ./...             # static checks
gofmt -l .                # list files needing formatting (should be empty)
go test ./...            # run all tests
go test -run TestName .  # run a single test
```

Running the binary:

```sh
go run . -config keymap.toml -grab=false -watch=false -verbose
```

- `-grab` defaults to `false`. **Never run with `-grab=true` outside of a
  deliberate, supervised test** — it exclusively grabs real keyboard
  input devices (`EVIOCGRAB`) and can lock the operator out of their own
  keyboard if the ruleset or engine has a bug. Sanity-check ungrabbed
  first (`-verbose` logs the matched WM_CLASS/layer/combo per keypress),
  then only enable `-grab` once satisfied.
- Config changes are validated by loading `keymap.toml` through
  `LoadConfig` — `config_test.go` asserts specific layers/combos/priority
  ordering exist as expected; run `go test` after editing the TOML.
- With `-watch` (default `true`), a running daemon also hot-reloads
  `keymap.toml` on edit: `watchConfig` (`main.go`) re-runs `LoadConfig` and,
  only on success, swaps the result into the engine via `Engine.SetLayers`
  (`engine.go`, mutex-guarded so it's safe against the concurrent device
  read-loop goroutines calling `transformKey`). A bad edit is logged and the
  previously loaded layers are left in place — it never crashes or blinds
  the daemon, only fails to apply. In-flight modifier state
  (`physHeld`/`outputHeld`/`heldPassthrough`) survives the swap untouched.
- `keypun.service` (systemd unit) is checked in but **not installed**.
  Deployment intentionally leaves `xkeysnail.service` disabled (not
  removed) as the rollback path — do not delete it or the Python package.

## Architecture

Single `main` package, no internal sub-packages. Read in this order to
understand the engine:

**`keys.go`** — evdev keycode table (`keyByName`/`keyName`), and the `Mod`
type: an 8-bit bitmask over L/R-specific modifiers (`ModLCtrl`, `ModRCtrl`,
... `ModRSuper`). A `ModReq` is one parsed modifier requirement from a
combo string — either an *exact* L/R bit, or a *generic family*
(`FamilyCtrl` = `ModLCtrl|ModRCtrl`, etc.) that xkeysnail resolves against
whichever side happens to be held. `ParseCombo` implements xkeysnail's `K()`
grammar (`"Super-KEY_2"`, `"LC-Key_1"`, `"C-Page_Up"`).

**`config.go`** — decodes `keymap.toml` into `Config{Layers []Layer}`.
Two combo types matter here:
- `Combo` (trigger/mapping key side): always fully expanded to concrete
  L/R bits before being used as a map key — a bare `"Super-c"` expands
  into *two* trigger entries (`LSuper-c` and `RSuper-c`), matching
  xkeysnail's `define_keymap` expansion. `expandTriggerCombos` does this,
  deduplicating repeated requirements for the same family first.
- `TargetCombo` (action/value side): keeps `[]ModReq` unresolved, because
  generic modifiers on the output side are resolved against *currently
  held* state at send time (see `engine.go`), not at load time.

`match`/`exclude` on a layer compile to a single anchored,
case-insensitive regexp (`compilePattern`), built by splicing set members
(`$name` refs into `[sets]`) or literal fragments verbatim — this is
intentional even for regex metacharacters (e.g. the `qemu-system-.*` set
member is a real wildcard, not escaped).

**`engine.go`** — the transform loop, and the part most likely to have
subtle bugs if touched carelessly. Key invariants ported from xkeysnail's
`transform.py`/`output.py`:
- Layer priority = registration (file) order. For each keypress, walk
  `Config.Layers` in order; the first layer whose `match`/`exclude`
  condition matches the WM_CLASS *and* whose `Map` contains this exact
  `Combo` wins. No match at any layer → forward the real event
  (`heldPassthrough` tracks it so the eventual release also forwards).
- `layers` is swapped wholesale by `SetLayers` under `layersMu` (an
  `RWMutex`) rather than mutated in place, so a config hot-reload (see
  `main.go` below) can't be observed half-applied by a concurrent
  `transformKey` call.
- Two separate modifier-state trackers: `physHeld` (what's physically
  held, used only to build the trigger `Combo` for matching) and
  `outputHeld` (what's currently held on the synthesized output side —
  can diverge from `physHeld` when a remap substitutes a different
  modifier, e.g. `Super-c` → `Ctrl-c` presses a synthetic Ctrl the user
  never touched).
- `sendCombo` is the tap-synthesis algorithm: release output modifiers
  the target doesn't need, press ones it needs but aren't held, tap the
  key (press+release), then restore (re-press) only the ones that were
  released — the freshly-pressed "missing" modifiers are deliberately
  *not* auto-released, so they stay logically down across repeated
  auto-repeat taps.
- `handleModifierEvent`'s cleanup cascade: whenever a **non-Shift**
  physical modifier transitions (press/release/repeat), replay that same
  action to every *other* currently-output-held modifier. This is what
  cleans up a "stuck" synthetic modifier (like the Ctrl above) as soon as
  the triggering physical modifier itself changes state — it's subtle
  and was reverse-engineered from `transform.py`'s `on_key`; don't
  simplify it away without re-reading that logic first.
- kinto.py never uses nested/mode-map keymaps (no mapping value is a
  literal dict), so unlike xkeysnail this engine has no mode-map
  machinery — every event is always "top level".

**`x11.go`** — `ActiveWindowClasses()`: `GetInputFocus` → `GetProperty`
(`WM_CLASS`) → on failure or a class containing `"FocusProxy"` (the Java
AWT/Swing focus-proxy workaround), recurse via `QueryTree` to the parent,
capped at `maxWindowTreeDepth`. Returns the single `WM_CLASS` class as a
one-element candidate list.

**`window.go`/`kwin.go`** — `WindowClassSource` abstracts "what does the
focused window report": `ActiveWindowClass*` returns *candidate* names that
each layer's `match`/`exclude` is tested against (Match succeeds if any
candidate matches; Exclude rejects if any candidate matches, see
`Layer.matches` in `config.go`). `openWindowSource` picks the backend:
`-window-backend=auto|kwin|x11`, auto preferring KWin and falling back to
X11. The KWin backend loads a small JS script into KWin via
`org.kde.KWin /Scripting` that listens to `workspace.windowActivated` and
calls the `org.keypun.Daemon` D-Bus method `Update(resourceClass,
resourceName)`; both KWin names become candidates (Wayland `resourceName`
is KWin's normalized app_id like `konsole`, matching the X11-era keymaps,
while `resourceClass` is the raw `org.kde.konsole`). When keypun runs as
root (systemd unit), it cannot rely on talking to the desktop user's
session bus, so `NewKWinWayland` spawns itself as `--kwin-bridge` with
dropped credentials for the `/run/user/<uid>/bus` owner; the helper owns
the D-Bus name, loads the script, and relays JSON-line updates over stdout
pipes while the root process keeps the evdev/uinput file descriptors.
KWin Wayland support is KWin/Plasma 6 specific; other Wayland compositors
have no standard focused-window query.

**`uinput.go`** — hand-rolled `/dev/uinput` device: the ioctl constants
(`uiSetEvBit`, `uiSetKeyBit`, `uiDevCreate`, `eviocgrab`, ...) aren't in
`golang.org/x/sys/unix` (they're UAPI magic numbers, not syscall
wrappers), so they're computed/hardcoded here. `inputEvent` and
`uinputUserDev` are serialized field-by-field via `encoding/binary` rather
than via `unsafe`, so Go's own struct padding never has to match C's.

**`main.go`** — device enumeration mirrors xkeysnail's
`is_keyboard_device`: must support `KEY_SPACE`/`KEY_A`/`KEY_Z`, must *not*
support `BTN_MOUSE` (queried via `EVIOCGBIT`, another ioctl not wrapped by
`x/sys/unix`). Non-`EV_KEY` events from a grabbed device (e.g. a
trackpoint's `EV_REL` motion) are forwarded verbatim, not through the
engine. Hotplug (`watchHotplug`, on `/dev/input`) and config-file
hot-reload (`watchConfig`, on `-config`'s parent directory) are both driven
by `fsnotify` (pure Go, no cgo — it's a thin wrapper over the same inotify
syscalls, unlike the raw ioctl constants above, which genuinely have no
`x/sys/unix` wrapper and so are still hand-coded). Both watchers target the
containing *directory*, not the file/device itself, since an atomic
rename-over-original (what editors and hotplug udev rules both do) orphans
a watch held on the original inode. `main` also handles the internal
`--kwin-bridge` helper entrypoint before `flag.Parse`, creates the uinput
device before opening the window backend (so a uinput failure cannot leave
a KWin script loaded), and selects the window backend with
`-window-backend` (`auto` default). The systemd unit keeps the X11-only
`xhost` pre-step with a leading `-` so it is non-fatal on Wayland sessions.

## Known, deliberate deviations from kinto.py/xkeysnail

Documented in `keymap.toml`'s header and in code comments — don't treat
these as bugs to "fix" toward bug-for-bug Python parity:
- `"Kinto-gui.py"`/`"Code"` layer matches were accidentally
  case-sensitive in the Python (missing `re.IGNORECASE`); here everything
  is case-insensitive.
- The tab-nav-override layer's original `"Angry*IP*Scanner"` was a regex
  typo (not the literal app name); spelled out as `"AngryIPScanner"`.
- Modifier "default side" selection (`ModReq.defaultBit`) always picks
  the left-hand key for every family. xkeysnail's equivalent
  (`Modifier.get_key()`) picks Right-Ctrl specifically for generic
  `Ctrl`, but only as an accident of CPython's small-set hashing — not a
  deliberate design choice, and invisible to every application since
  L/R-Ctrl are semantically identical.
