package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sync"
	"syscall"
	"unsafe"

	"github.com/fsnotify/fsnotify"
	"golang.org/x/sys/unix"
)

// keypunOutputDeviceName must match the name UinputDevice registers, so
// the device enumerator can recognize and skip our own synthesized
// keyboard - the same belt-and-suspenders exclusion xkeysnail applies to
// "py-evdev-uinput" (its own output device) in addition to the
// no-BTN_MOUSE capability check.
const keypunOutputDeviceName = "keypun virtual keyboard"

func main() {
	// Internal entrypoint for the unprivileged KWin helper spawned by
	// NewKWinWayland when keypun runs as root. Checked before flag.Parse so
	// it does not pollute --help.
	if len(os.Args) > 1 && os.Args[1] == kwinBridgeArg {
		if err := runKWinBridge(); err != nil {
			log.Printf("kwin bridge: %v", err)
			os.Exit(1)
		}
		return
	}

	configPath := flag.String("config", "/etc/keypun/keymap.toml", "path to keymap.toml")
	verbose := flag.Bool("verbose", false, "log focused window classes and matched layer per keypress")
	grab := flag.Bool("grab", false, "exclusively grab matched keyboard devices (dangerous: run ungrabbed first to sanity-check the ruleset)")
	watch := flag.Bool("watch", true, "watch /dev/input for hotplugged keyboards, and the config file for edits")
	windowBackend := flag.String("window-backend", "auto", "focused-window source: auto, kwin (KWin Wayland/X11), or x11")
	flag.Parse()

	cfg, err := LoadConfig(*configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	log.Printf("loaded %d layers from %s", len(cfg.Layers), *configPath)

	output, err := NewUinputDevice(keypunOutputDeviceName)
	if err != nil {
		log.Fatalf("create uinput device: %v", err)
	}
	defer output.Close()

	windows, err := openWindowSource(*windowBackend)
	if err != nil {
		log.Fatalf("window backend: %v", err)
	}
	defer windows.Close()

	engine := NewEngine(cfg, output, windows)
	engine.Verbose = *verbose

	mgr := newDeviceManager(engine, output, *grab)
	defer mgr.closeAll()

	initial, err := discoverKeyboards()
	if err != nil {
		log.Fatalf("enumerate /dev/input: %v", err)
	}
	for _, path := range initial {
		mgr.addDevice(path)
	}
	if len(mgr.devices) == 0 {
		log.Printf("warning: no keyboard-ish devices found under /dev/input - do you have permission to read it?")
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	if *watch {
		hotplugWatcher, err := startHotplugWatch(mgr)
		if err != nil {
			log.Printf("watch /dev/input: %v (hotplug watch disabled)", err)
		} else {
			defer hotplugWatcher.Close()
			log.Printf("watching /dev/input for hotplugged keyboards")
		}

		configWatcher, err := startConfigWatch(*configPath, engine)
		if err != nil {
			log.Printf("watch config: %v (config hot-reload disabled)", err)
		} else {
			defer configWatcher.Close()
			log.Printf("watching %s for changes", *configPath)
		}
	}

	<-sigCh
	log.Printf("shutting down")
}

// discoverKeyboards enumerates /dev/input/event* and returns the paths of
// devices that look keyboard-ish, mirroring xkeysnail's
// select_device()/DeviceFilter with no explicit device list.
func discoverKeyboards() ([]string, error) {
	entries, err := os.ReadDir("/dev/input")
	if err != nil {
		return nil, err
	}
	eventNode := regexp.MustCompile(`^event\d+$`)
	var out []string
	for _, ent := range entries {
		if !eventNode.MatchString(ent.Name()) {
			continue
		}
		path := filepath.Join("/dev/input", ent.Name())
		if looksLikeKeyboard(path) {
			out = append(out, path)
		}
	}
	return out, nil
}

func looksLikeKeyboard(path string) bool {
	f, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return false
	}
	defer f.Close()

	if name, err := deviceName(f); err == nil && name == keypunOutputDeviceName {
		return false
	}

	bits, err := eviocgbit(f, evKey, 96)
	if err != nil {
		return false
	}
	hasSpace := testBit(bits, KeySpace)
	hasA := testBit(bits, KeyA)
	hasZ := testBit(bits, KeyZ)
	hasBtnMouse := testBit(bits, BtnLeft) // BTN_MOUSE == BTN_LEFT == 0x110
	return hasSpace && hasA && hasZ && !hasBtnMouse
}

func testBit(bits []byte, code int) bool {
	idx := code / 8
	if idx >= len(bits) {
		return false
	}
	return bits[idx]&(1<<uint(code%8)) != 0
}

// --- raw ioctl helpers not covered by golang.org/x/sys/unix ---

const (
	iocRead      = 2
	iocNRBits    = 8
	iocTypeBits  = 8
	iocSizeBits  = 14
	iocNRShift   = 0
	iocTypeShift = iocNRShift + iocNRBits
	iocSizeShift = iocTypeShift + iocTypeBits
	iocDirShift  = iocSizeShift + iocSizeBits
)

func ioc(dir, typ, nr, size uintptr) uintptr {
	return (dir << iocDirShift) | (typ << iocTypeShift) | (nr << iocNRShift) | (size << iocSizeShift)
}

// eviocgbit reads the bitmap of supported codes for event type ev (e.g.
// evKey) into a buffer of the given length, via EVIOCGBIT(ev, len).
func eviocgbit(f *os.File, ev int, length int) ([]byte, error) {
	buf := make([]byte, length)
	req := ioc(iocRead, uintptr('E'), uintptr(0x20+ev), uintptr(length))
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), req, uintptr(unsafe.Pointer(&buf[0])))
	if errno != 0 {
		return nil, errno
	}
	return buf, nil
}

// deviceName reads a device's name via EVIOCGNAME.
func deviceName(f *os.File) (string, error) {
	buf := make([]byte, 256)
	req := ioc(iocRead, uintptr('E'), 0x06, uintptr(len(buf)))
	n, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), req, uintptr(unsafe.Pointer(&buf[0])))
	if errno != 0 {
		return "", errno
	}
	length := int(n)
	if length > 0 && buf[length-1] == 0 {
		length--
	}
	return string(buf[:length]), nil
}

// --- device management ---

type trackedDevice struct {
	f    *os.File
	path string
}

type deviceManager struct {
	mu      sync.Mutex
	devices map[string]*trackedDevice
	engine  *Engine
	output  *UinputDevice
	grab    bool
}

func newDeviceManager(engine *Engine, output *UinputDevice, grab bool) *deviceManager {
	return &deviceManager{
		devices: make(map[string]*trackedDevice),
		engine:  engine,
		output:  output,
		grab:    grab,
	}
}

func (m *deviceManager) addDevice(path string) {
	m.mu.Lock()
	if _, exists := m.devices[path]; exists {
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()

	f, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		log.Printf("open %s: %v", path, err)
		return
	}

	name, _ := deviceName(f)
	if m.grab {
		if err := GrabDevice(f); err != nil {
			log.Printf("grab %s (%s): %v", path, name, err)
			f.Close()
			return
		}
	}

	dev := &trackedDevice{f: f, path: path}
	m.mu.Lock()
	m.devices[path] = dev
	m.mu.Unlock()

	mode := "ungrabbed (test mode)"
	if m.grab {
		mode = "grabbed"
	}
	log.Printf("keyboard device online: %s (%s) [%s]", path, name, mode)

	go m.readLoop(dev)
}

func (m *deviceManager) readLoop(dev *trackedDevice) {
	buf := make([]byte, inputEventSize*64)
	for {
		n, err := dev.f.Read(buf)
		if err != nil {
			log.Printf("device removed: %s (%v)", dev.path, err)
			m.mu.Lock()
			delete(m.devices, dev.path)
			m.mu.Unlock()
			dev.f.Close()
			return
		}
		for off := 0; off+inputEventSize <= n; off += inputEventSize {
			ev, err := decodeEvent(buf[off : off+inputEventSize])
			if err != nil {
				continue
			}
			if ev.Type == evKey {
				m.engine.HandleEvent(ev.Code, ev.Value)
			} else {
				// Non-key events (e.g. a trackpoint's EV_REL motion) pass
				// straight through, exactly like xkeysnail's send_event.
				m.output.SendRaw(ev.Type, ev.Code, ev.Value)
			}
		}
	}
}

func (m *deviceManager) closeAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for path, dev := range m.devices {
		if m.grab {
			unix.IoctlSetInt(int(dev.f.Fd()), eviocgrab, 0)
		}
		dev.f.Close()
		delete(m.devices, path)
	}
}

// startConfigWatch watches the directory containing path for edits to that
// file and hot-reloads it into engine on change. Watching the *directory*
// rather than the file itself is deliberate: editors and config-management
// tools commonly replace a file by writing a temp file and renaming it over
// the original, which orphans a watch held on the original inode.
func startConfigWatch(path string, engine *Engine) (*fsnotify.Watcher, error) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("create watcher: %w", err)
	}
	dir := filepath.Dir(path)
	if err := watcher.Add(dir); err != nil {
		watcher.Close()
		return nil, fmt.Errorf("add watch on %s: %w", dir, err)
	}
	go watchConfig(watcher, path, engine)
	return watcher, nil
}

// watchConfig reloads path into engine whenever a create/write event names
// it, keeping the previously loaded (known-good) layers in place if the new
// version fails to parse or validate - a bad edit should never crash or
// blind the running daemon, only fail to apply.
func watchConfig(watcher *fsnotify.Watcher, path string, engine *Engine) {
	base := filepath.Base(path)
	for {
		select {
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			if event.Op&(fsnotify.Create|fsnotify.Write) == 0 || filepath.Base(event.Name) != base {
				continue
			}

			cfg, err := LoadConfig(path)
			if err != nil {
				log.Printf("reload %s: %v (keeping previous config)", path, err)
				continue
			}
			engine.SetLayers(cfg.Layers)
			log.Printf("reloaded %d layers from %s", len(cfg.Layers), path)

		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			log.Printf("config watch error: %v", err)
		}
	}
}

// startHotplugWatch watches /dev/input for newly-appeared keyboard-ish
// devices, mirroring xkeysnail's add_new_device.
func startHotplugWatch(mgr *deviceManager) (*fsnotify.Watcher, error) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("create watcher: %w", err)
	}
	if err := watcher.Add("/dev/input"); err != nil {
		watcher.Close()
		return nil, fmt.Errorf("add watch on /dev/input: %w", err)
	}
	go watchHotplug(watcher, mgr)
	return watcher, nil
}

func watchHotplug(watcher *fsnotify.Watcher, mgr *deviceManager) {
	eventNode := regexp.MustCompile(`^event\d+$`)
	for {
		select {
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			if event.Op&(fsnotify.Create|fsnotify.Chmod) == 0 {
				continue
			}
			name := filepath.Base(event.Name)
			if !eventNode.MatchString(name) {
				continue
			}
			if looksLikeKeyboard(event.Name) {
				mgr.addDevice(event.Name)
			}

		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			log.Printf("hotplug watch error: %v", err)
		}
	}
}
