package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// Linux input-event-codes.h / uinput.h constants not exposed by
// golang.org/x/sys/unix (these are UAPI ioctl magic numbers, not syscall
// wrappers, so the package doesn't carry them).
const (
	evSyn = 0x00
	evKey = 0x01
	evRel = 0x02

	synReport = 0

	// _IO('U', 1), _IO('U', 2)
	uiDevCreate  = 0x5501
	uiDevDestroy = 0x5502
	// _IOW('U', 100, int), _IOW('U', 101, int), _IOW('U', 102, int)
	uiSetEvBit  = 0x40045564
	uiSetKeyBit = 0x40045565
	uiSetRelBit = 0x40045566

	// _IOW('E', 0x90, int) - grab/ungrab an input device exclusively.
	eviocgrab = 0x40044590

	uinputMaxNameSize = 80
	absCnt            = 64
)

// inputEvent mirrors struct input_event on 64-bit Linux: two 64-bit
// timeval fields (seconds/microseconds - the kernel fills the timestamp
// in on read and ignores it on write) followed by type/code/value. Fields
// are serialized in order with encoding/binary, so Go's own struct
// padding rules never come into play.
type inputEvent struct {
	Sec   int64
	Usec  int64
	Type  uint16
	Code  uint16
	Value int32
}

const inputEventSize = 24 // 8+8+2+2+4

func encodeEvent(typ, code uint16, value int32) []byte {
	buf := new(bytes.Buffer)
	binary.Write(buf, binary.LittleEndian, inputEvent{Type: typ, Code: code, Value: value})
	return buf.Bytes()
}

func decodeEvent(b []byte) (inputEvent, error) {
	var ev inputEvent
	if len(b) < inputEventSize {
		return ev, fmt.Errorf("short input_event read: %d bytes", len(b))
	}
	r := bytes.NewReader(b)
	if err := binary.Read(r, binary.LittleEndian, &ev); err != nil {
		return ev, err
	}
	return ev, nil
}

// uinputUserDev mirrors struct uinput_user_dev: fixed-size name, input_id,
// ff_effects_max, and four absmax/absmin/absfuzz/absflat[ABS_CNT] arrays
// we leave zeroed (we register no absolute axes).
type uinputUserDev struct {
	Name         [uinputMaxNameSize]byte
	BusType      uint16
	Vendor       uint16
	Product      uint16
	Version      uint16
	FFEffectsMax uint32
	Absmax       [absCnt]int32
	Absmin       [absCnt]int32
	Absfuzz      [absCnt]int32
	Absflat      [absCnt]int32
}

// UinputDevice is the virtual output keyboard/mouse keypun synthesizes
// remapped events on. Registering the full key set plus mouse buttons and
// relative axes (mirroring xkeysnail's output device) means grabbed
// devices' non-key events - e.g. a trackpoint's motion/buttons - still
// reach applications untouched.
type UinputDevice struct {
	f *os.File
}

func NewUinputDevice(name string) (*UinputDevice, error) {
	f, err := os.OpenFile("/dev/uinput", os.O_WRONLY, 0)
	if err != nil {
		return nil, fmt.Errorf("open /dev/uinput: %w", err)
	}

	fd := int(f.Fd())

	if err := unix.IoctlSetInt(fd, uiSetEvBit, evKey); err != nil {
		f.Close()
		return nil, fmt.Errorf("UI_SET_EVBIT EV_KEY: %w", err)
	}
	if err := unix.IoctlSetInt(fd, uiSetEvBit, evRel); err != nil {
		f.Close()
		return nil, fmt.Errorf("UI_SET_EVBIT EV_REL: %w", err)
	}

	for _, code := range allRegisteredKeycodes() {
		if err := unix.IoctlSetInt(fd, uiSetKeyBit, int(code)); err != nil {
			f.Close()
			return nil, fmt.Errorf("UI_SET_KEYBIT %d: %w", code, err)
		}
	}
	for _, code := range []int{BtnLeft, BtnRight, BtnMiddle, BtnSide, BtnExtra} {
		if err := unix.IoctlSetInt(fd, uiSetKeyBit, code); err != nil {
			f.Close()
			return nil, fmt.Errorf("UI_SET_KEYBIT %d: %w", code, err)
		}
	}
	for _, code := range []int{RelX, RelY, RelWheel} {
		if err := unix.IoctlSetInt(fd, uiSetRelBit, code); err != nil {
			f.Close()
			return nil, fmt.Errorf("UI_SET_RELBIT %d: %w", code, err)
		}
	}

	var dev uinputUserDev
	copy(dev.Name[:], name)
	dev.BusType = 0x03 // BUS_USB
	dev.Vendor = 0x1
	dev.Product = 0x1
	dev.Version = 1

	buf := new(bytes.Buffer)
	if err := binary.Write(buf, binary.LittleEndian, &dev); err != nil {
		f.Close()
		return nil, fmt.Errorf("encode uinput_user_dev: %w", err)
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		f.Close()
		return nil, fmt.Errorf("write uinput_user_dev: %w", err)
	}

	if err := unix.IoctlSetInt(fd, uiDevCreate, 0); err != nil {
		f.Close()
		return nil, fmt.Errorf("UI_DEV_CREATE: %w", err)
	}

	return &UinputDevice{f: f}, nil
}

// SendKeyAction writes an EV_KEY event for code/action followed by a
// SYN_REPORT, exactly mirroring xkeysnail's send_key_action (one write +
// sync per event; no batching).
func (u *UinputDevice) SendKeyAction(code uint16, action int32) error {
	return u.SendRaw(evKey, code, action)
}

// SendRaw writes one raw event of any type followed by a SYN_REPORT,
// mirroring xkeysnail's send_event - used to forward non-EV_KEY events
// (e.g. a trackpoint's EV_REL motion) from a grabbed device untouched.
func (u *UinputDevice) SendRaw(typ, code uint16, value int32) error {
	if _, err := u.f.Write(encodeEvent(typ, code, value)); err != nil {
		return err
	}
	_, err := u.f.Write(encodeEvent(evSyn, synReport, 0))
	return err
}

func (u *UinputDevice) Close() {
	unix.IoctlSetInt(int(u.f.Fd()), uiDevDestroy, 0)
	u.f.Close()
}

// GrabDevice exclusively grabs a physical input device (EVIOCGRAB) so its
// events reach only keypun, never the rest of the X/Wayland session
// directly - keypun re-synthesizes everything (remapped or not) via the
// uinput device above.
func GrabDevice(f *os.File) error {
	return unix.IoctlSetInt(int(f.Fd()), eviocgrab, 1)
}

func allRegisteredKeycodes() []uint16 {
	codes := make([]uint16, 0, len(keyByName))
	for _, code := range keyByName {
		codes = append(codes, code)
	}
	return codes
}
