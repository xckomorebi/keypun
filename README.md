# keypun

A per-application conditional key remapper for Linux (X11 and KWin Wayland),
written in Go.

keypun replaces [xkeysnail](https://github.com/mooz/xkeysnail) (broken by
an upstream `python-evdev` rename, and unmaintained). `keyd` was
considered too, but it remaps at the kernel evdev layer with no knowledge
of the focused window, so it can't express per-application overrides.
keypun grabs keyboard input devices directly, looks up the focused
window's class/app_id, and remaps according to which application is
focused — reproducing xkeysnail's exact per-app conditional semantics:
layer priority by registration order, exact modifier+key combo matching,
and synchronous-tap combo synthesis.

`keymap.toml` shipped in this repo is a straight transliteration of every
rule in `~/.config/kinto/kinto.py` (Dolphin/file-manager overrides,
Chrome/browser shortcuts, terminal tab-switching, emacs-style bindings,
launcher hotkeys, ...), in the same order, so existing muscle memory
carries over.

## How it works

1. Enumerate `/dev/input/event*`, identify keyboard-ish devices (has
   `KEY_A`/`KEY_Z`/`KEY_SPACE`, no `BTN_MOUSE`), and exclusively grab
   them.
2. On each keypress, ask for the focused window's class candidate(s):
   - **KWin backend** (default on KDE Plasma, both Wayland and X11):
     keypun loads a small KWin script that watches
     `workspace.windowActivated` and reports the active window's
     `resourceName` and `resourceClass` to keypun over the session
     D-Bus. When keypun runs as root (the systemd unit does), it spawns
     an unprivileged `--kwin-bridge` helper as the desktop user to own
     that D-Bus name and talk to KWin, relaying updates over a pipe.
   - **X11 backend** (`-window-backend=x11`): pure-Go (no cgo) `xgb`
     connection that reads the focused window's `WM_CLASS`.
3. Walk `keymap.toml`'s layers top to bottom; the first layer whose
   `match`/`exclude` condition fits any class candidate *and* defines
   this exact combo wins.
4. Re-emit the result (remapped or passed through) via a synthesized
   `/dev/uinput` device.

Wayland notes: the input path (evdev grab + uinput) is identical on X11
and Wayland. Window tracking on Wayland is compositor-specific and
currently implemented for KWin (Plasma 6); on other compositors
`-window-backend=auto` falls back to X11, which can only see XWayland
windows.

See [CLAUDE.md](CLAUDE.md) for the engine internals (modifier
reconciliation, the stuck-modifier cleanup cascade, etc.).

## Build

```sh
make build      # or: go build ./...
make test       # go test ./...
make vet        # go vet ./...
make fmt-check  # gofmt -l .
```

## Configure

`keymap.toml` has a `[sets]` table of named, reusable `WM_CLASS` lists,
and an ordered list of `[[layer]]` tables:

```toml
[sets]
terminals = ["alacritty", "kitty", "konsole", "qemu-system-.*"]

[[layer]]
name = "Dolphin overrides"
match = "dolphin"          # a set ref ("$terminals"), a literal
                            # case-insensitive regex, or an array of either
  [layer.map]
  "Super-KEY_2" = "C-KEY_3"           # single combo
  "Super-comma" = ["Alt-E", "N"]      # macro: combos tapped in sequence
  "Super-U"     = { exec = ["picom-trans", "-tc"] } # launch a command
  "Alt-Tab"     = "passthrough"       # forward the real event/hold-state

[[layer]]
name = "General GUI"
exclude = "$terminals"      # matches everything *except* this set
```

Combo strings use xkeysnail's own grammar: modifier prefixes
(`LC`/`RC`/`C` for Ctrl, `LM`/`RM`/`M`/`Alt`, `LShift`/`RShift`/`Shift`,
`LSuper`/`RSuper`/`Super`) joined with `-`, followed by a key name (e.g.
`"Super-KEY_2"`, `"LC-Key_1"`, `"C-Page_Up"`). A bare modifier (`Super`,
`Ctrl`, ...) on the *trigger* side matches either physical side; on the
*target* side it resolves against whatever's already held at send time.

After editing `keymap.toml`, run `go test ./...` —
[config_test.go](config_test.go) checks specific layers/combos/priority
ordering still parse as expected.

A running daemon (with `-watch`, the default) also picks up `keymap.toml`
edits live — no restart needed. The file is re-validated the same way as
on startup; if it fails to parse, the previous good config stays active
and the error is logged, so a bad edit never crashes or blinds the daemon.

## Run

```sh
go run . -config keymap.toml -grab=false -verbose
```

| Flag | Default | Meaning |
|---|---|---|
| `-config` | `/etc/keypun/keymap.toml` | path to the keymap |
| `-verbose` | `false` | log WM_CLASS + matched layer per keypress |
| `-grab` | `false` | exclusively grab matched keyboard devices |
| `-watch` | `true` | watch `/dev/input` for hotplugged keyboards, and `-config` for edits (hot-reload) |
| `-window-backend` | `auto` | focused-window source: `auto` (prefer KWin, fall back to X11), `kwin`, or `x11` |

**`-grab=true` exclusively grabs real input devices.** A bug can lock you
out of your own keyboard. Always sanity-check a config change ungrabbed
and verbose first, and keep a second way into the machine (SSH, a spare
keyboard) handy before testing grabbed.

## Deploy

```sh
sudo make install    # installs the binary, /etc/keypun/keymap.toml, and
                      # the systemd unit (does not enable it)
sudo systemctl daemon-reload
sudo systemctl enable --now keypun
journalctl -u keypun -f
```

To roll back, stop the service — the kernel drops the `EVIOCGRAB` on exit
and your keyboards go back to behaving normally:

```sh
sudo systemctl disable --now keypun
```

`sudo make uninstall` removes the keypun binary and unit, leaving
`/etc/keypun/keymap.toml` in place.

If you're migrating from another remapping daemon (xkeysnail, keyd, ...),
disable it before enabling keypun — two daemons grabbing the same
keyboard will fight over it.
