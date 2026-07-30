package main

import (
	"flag"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// keypunOutputDeviceName must match the name UinputDevice registers, so
// the device enumerator can recognize and skip our own synthesized
// keyboard - the same belt-and-suspenders exclusion xkeysnail applies to
// "py-evdev-uinput" (its own output device) in addition to the
// no-BTN_MOUSE capability check.
const keypunOutputDeviceName = "keypun virtual keyboard"

func main() {
	configPath := flag.String("config", "/etc/keypun/keymap.toml", "path to keymap.toml")
	verbose := flag.Bool("verbose", false, "log WM_CLASS and matched layer per keypress")
	grab := flag.Bool("grab", false, "exclusively grab matched keyboard devices (dangerous: run ungrabbed first to sanity-check the ruleset)")
	watch := flag.Bool("watch", true, "watch /dev/input for hotplugged keyboards")
	flag.Parse()

	cfg, err := LoadConfig(*configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	log.Printf("loaded %d layers from %s", len(cfg.Layers), *configPath)

	x11, err := NewX11()
	if err != nil {
		log.Fatalf("connect to X11 (is DISPLAY set and reachable?): %v", err)
	}
	defer x11.Close()

	output, err := NewUinputDevice(keypunOutputDeviceName)
	if err != nil {
		log.Fatalf("create uinput device: %v", err)
	}
	defer output.Close()

	engine := NewEngine(cfg, output, x11)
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

	var inotifyFd int = -1
	if *watch {
		inotifyFd, err = unix.InotifyInit1(unix.IN_CLOEXEC)
		if err != nil {
			log.Printf("inotify init: %v (hotplug watch disabled)", err)
		} else {
			if _, err := unix.InotifyAddWatch(inotifyFd, "/dev/input", unix.IN_CREATE|unix.IN_ATTRIB); err != nil {
				log.Printf("inotify add watch: %v (hotplug watch disabled)", err)
				unix.Close(inotifyFd)
				inotifyFd = -1
			} else {
				log.Printf("watching /dev/input for hotplugged keyboards")
			}
		}
	}

	if inotifyFd >= 0 {
		go watchHotplug(inotifyFd, mgr)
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

// watchHotplug reads inotify CREATE/ATTRIB events on /dev/input and grabs
// any newly-appeared keyboard-ish device, mirroring xkeysnail's
// add_new_device.
func watchHotplug(fd int, mgr *deviceManager) {
	buf := make([]byte, 4096)
	for {
		n, err := unix.Read(fd, buf)
		if err != nil {
			log.Printf("inotify read: %v", err)
			return
		}
		off := 0
		for off < n {
			raw := (*unix.InotifyEvent)(unsafe.Pointer(&buf[off]))
			nameLen := int(raw.Len)
			var name string
			if nameLen > 0 {
				name = strings.TrimRight(string(buf[off+unix.SizeofInotifyEvent:off+unix.SizeofInotifyEvent+nameLen]), "\x00")
			}
			off += unix.SizeofInotifyEvent + nameLen

			if name == "" || !strings.HasPrefix(name, "event") {
				continue
			}
			if _, err := strconv.Atoi(strings.TrimPrefix(name, "event")); err != nil {
				continue
			}
			path := filepath.Join("/dev/input", name)
			if looksLikeKeyboard(path) {
				mgr.addDevice(path)
			}
		}
	}
}
