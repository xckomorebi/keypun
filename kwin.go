package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/godbus/dbus/v5"
)

// KWin Wayland focuses windows via a private kernel/plasma protocol, so
// there is no global "what is focused" query any unprivileged client can
// make. Instead keypun loads a tiny KWin script (via the org.kde.KWin
// Scripting D-Bus interface) that watches workspace.windowActivated and calls
// back into a D-Bus service keypun owns, forwarding the active window's
// resourceClass/resourceName.
//
// When keypun runs as root (the systemd unit does, to open evdev devices),
// it cannot assume it may connect to the desktop user's session bus. So in
// that case it spawns itself with --kwin-bridge after dropping credentials
// to the desktop user, and the unprivileged helper owns the D-Bus name and
// talks to KWin. The helper relays window changes to the root process over
// stdout as line-delimited JSON.

const (
	kwinBusName    = "org.keypun.Daemon"
	kwinObjectPath = "/org/keypun/Daemon"
	kwinInterface  = "org.keypun.Daemon"
	kwinScriptName = "keypun"
	kwinBridgeArg  = "--kwin-bridge"
)

// kwinScript is loaded into KWin via org.kde.KWin /Scripting. It works on
// KWin 6 (workspace.activeWindow/windowActivated) and falls back to the
// KWin 5 names (activeClient/clientActivated).
const kwinScript = `
function keypunActiveWindow() {
    return workspace.activeWindow !== undefined ? workspace.activeWindow : workspace.activeClient;
}
function keypunPublishActiveWindow() {
    var w = keypunActiveWindow();
    var cls = (w && w.resourceClass) ? String(w.resourceClass) : "";
    var name = (w && w.resourceName) ? String(w.resourceName) : "";
    callDBus("` + kwinBusName + `", "` + kwinObjectPath + `", "` + kwinInterface + `", "Update", cls, name);
}
keypunPublishActiveWindow();
if (workspace.windowActivated) {
    workspace.windowActivated.connect(keypunPublishActiveWindow);
} else if (workspace.clientActivated) {
    workspace.clientActivated.connect(keypunPublishActiveWindow);
}
`

// windowClassCandidates returns the names xkeysnail/keypun layers should be
// matched against for a Wayland window. resourceName is the normalized
// instance-ish name KWin derives from the app_id ("dolphin" for
// org.kde.dolphin, "alacritty" for Alacritty), which is what X11 keymaps
// were written against; resourceClass is the raw app_id/class.
func windowClassCandidates(class, name string) []string {
	var out []string
	if name != "" {
		out = append(out, name)
	}
	if class != "" && class != name {
		out = append(out, class)
	}
	return out
}

// kwinSession is one live connection to the KWin scripting interface plus
// the D-Bus service KWin calls back into. It implements WindowClassSource.
type kwinSession struct {
	conn       *dbus.Conn
	scriptPath string
	onChange   func(class, name string)

	mu    sync.RWMutex
	class string
	name  string

	closeOnce sync.Once
}

func (s *kwinSession) ActiveWindowClasses() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return windowClassCandidates(s.class, s.name)
}

// Update is the D-Bus method the KWin script invokes. godbus exports methods
// by reflection, so the signature (two strings, *dbus.Error) is the wire
// contract.
func (s *kwinSession) Update(class, name string) *dbus.Error {
	s.mu.Lock()
	s.class, s.name = class, name
	cb := s.onChange
	s.mu.Unlock()
	if cb != nil {
		cb(class, name)
	}
	return nil
}

func (s *kwinSession) Close() {
	s.closeOnce.Do(func() {
		_ = kwinScriptingCall(s.conn, "unloadScript", kwinScriptName)
		if s.scriptPath != "" {
			_ = os.Remove(s.scriptPath)
		}
		_ = s.conn.Close()
	})
}

func newKWinSession(onChange func(class, name string)) (*kwinSession, error) {
	conn, err := connectKWinBus()
	if err != nil {
		return nil, err
	}
	s := &kwinSession{conn: conn, onChange: onChange}
	ok := false
	defer func() {
		if !ok {
			_ = conn.Close()
		}
	}()

	if err := conn.Export(s, dbus.ObjectPath(kwinObjectPath), kwinInterface); err != nil {
		return nil, fmt.Errorf("export D-Bus service: %w", err)
	}
	reply, err := conn.RequestName(kwinBusName, dbus.NameFlagDoNotQueue)
	if err != nil {
		return nil, fmt.Errorf("request D-Bus name %s: %w", kwinBusName, err)
	}
	if reply != dbus.RequestNameReplyPrimaryOwner {
		return nil, fmt.Errorf("D-Bus name %s already owned", kwinBusName)
	}

	f, err := os.CreateTemp("", "keypun-kwin-*.js")
	if err != nil {
		return nil, fmt.Errorf("create KWin script: %w", err)
	}
	scriptPath := f.Name()
	if _, err := f.WriteString(kwinScript); err != nil {
		f.Close()
		os.Remove(scriptPath)
		return nil, fmt.Errorf("write KWin script: %w", err)
	}
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		os.Remove(scriptPath)
		return nil, fmt.Errorf("chmod KWin script: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(scriptPath)
		return nil, fmt.Errorf("close KWin script: %w", err)
	}
	s.scriptPath = scriptPath
	defer func() {
		if !ok {
			os.Remove(scriptPath)
		}
	}()

	// Drop any stale copy left by a previous keypun before loading ours.
	_ = kwinScriptingCall(conn, "unloadScript", kwinScriptName)
	if err := kwinScriptingCall(conn, "loadScript", scriptPath, kwinScriptName); err != nil {
		_ = kwinScriptingCall(conn, "unloadScript", kwinScriptName)
		return nil, fmt.Errorf("load KWin script: %w", err)
	}
	if err := kwinScriptingCall(conn, "start"); err != nil {
		_ = kwinScriptingCall(conn, "unloadScript", kwinScriptName)
		return nil, fmt.Errorf("start KWin script: %w", err)
	}

	ok = true
	return s, nil
}

func kwinScriptingCall(conn *dbus.Conn, method string, args ...interface{}) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	obj := conn.Object("org.kde.KWin", dbus.ObjectPath("/Scripting"))
	return obj.CallWithContext(ctx, "org.kde.kwin.Scripting."+method, 0, args...).Err
}

// connectKWinBus finds a session bus on which org.kde.KWin is running.
// Running as root there is no DBUS_SESSION_BUS_ADDRESS in the environment,
// so it also probes /run/user/*/bus.
func connectKWinBus() (*dbus.Conn, error) {
	var addrs []string
	seen := map[string]bool{}
	addAddr := func(a string) {
		if a != "" && !seen[a] {
			seen[a] = true
			addrs = append(addrs, a)
		}
	}

	if a := os.Getenv("DBUS_SESSION_BUS_ADDRESS"); a != "" && a != "autolaunch:" {
		addAddr(a)
	}
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		addAddr("unix:path=" + filepath.Join(dir, "bus"))
	}
	if os.Geteuid() == 0 {
		matches, _ := filepath.Glob("/run/user/*/bus")
		sort.Strings(matches)
		for _, m := range matches {
			addAddr("unix:path=" + m)
		}
	}

	var lastErr error
	for _, addr := range addrs {
		conn, err := dbus.Connect(addr)
		if err != nil {
			lastErr = err
			continue
		}
		var hasOwner bool
		call := conn.BusObject().Call("org.freedesktop.DBus.NameHasOwner", 0, "org.kde.KWin")
		if call.Err == nil {
			_ = call.Store(&hasOwner)
		}
		if hasOwner {
			return conn, nil
		}
		lastErr = fmt.Errorf("org.kde.KWin not present on %s", addr)
		_ = conn.Close()
	}
	if lastErr == nil {
		lastErr = errors.New("no session bus address found")
	}
	return nil, fmt.Errorf("cannot reach KWin over session D-Bus: %w", lastErr)
}

// NewKWinWayland returns the KWin window-class backend. When keypun runs as
// root it spawns an unprivileged --kwin-bridge helper as the desktop user
// instead of talking to the user's session bus directly.
func NewKWinWayland() (WindowClassSource, error) {
	if os.Geteuid() == 0 {
		return newKWinBridge()
	}
	sess, err := newKWinSession(nil)
	if err != nil {
		return nil, err
	}
	return sess, nil
}

// --- unprivileged helper (keypun --kwin-bridge) ---

type kwinBridgeMessage struct {
	Type  string `json:"type"` // "ready", "update", or "error"
	Class string `json:"class,omitempty"`
	Name  string `json:"name,omitempty"`
	Error string `json:"error,omitempty"`
}

// runKWinBridge is the helper entrypoint. It runs as the desktop user, owns
// org.keypun.Daemon on the session bus, and writes focused-window updates
// to stdout until stdin is closed or it receives a signal.
func runKWinBridge() error {
	var emitMu sync.Mutex
	emit := func(msg kwinBridgeMessage) error {
		emitMu.Lock()
		defer emitMu.Unlock()
		return json.NewEncoder(os.Stdout).Encode(msg)
	}

	sess, err := newKWinSession(func(class, name string) {
		_ = emit(kwinBridgeMessage{Type: "update", Class: class, Name: name})
	})
	if err != nil {
		_ = emit(kwinBridgeMessage{Type: "error", Error: err.Error()})
		return err
	}
	defer sess.Close()

	if err := emit(kwinBridgeMessage{Type: "ready"}); err != nil {
		return err
	}

	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		close(done)
	}()
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case <-done:
	case <-sigCh:
	}
	return nil
}

// --- root-side bridge supervisor ---

type desktopUser struct {
	uid, gid   int
	runtimeDir string
}

type kwinBridge struct {
	cmd    *exec.Cmd
	stdin  *os.File
	stdout *os.File
	exitCh chan struct{}

	mu    sync.RWMutex
	class string
	name  string

	closeOnce sync.Once
}

func (b *kwinBridge) ActiveWindowClasses() []string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return windowClassCandidates(b.class, b.name)
}

func (b *kwinBridge) Close() {
	b.closeOnce.Do(func() {
		_ = b.stdin.Close()
		select {
		case <-b.exitCh:
		case <-time.After(2 * time.Second):
			if b.cmd.Process != nil {
				_ = b.cmd.Process.Kill()
			}
			<-b.exitCh
		}
		_ = b.stdout.Close()
	})
}

func newKWinBridge() (WindowClassSource, error) {
	users := discoverDesktopUsers()
	if len(users) == 0 {
		return nil, errors.New("no desktop user session bus found under /run/user")
	}
	var lastErr error
	for _, u := range users {
		b, err := startKWinBridge(u)
		if err == nil {
			return b, nil
		}
		lastErr = err
		log.Printf("KWin bridge for user %d: %v", u.uid, err)
	}
	return nil, fmt.Errorf("start KWin bridge: %w", lastErr)
}

func discoverDesktopUsers() []desktopUser {
	matches, _ := filepath.Glob("/run/user/*")
	sort.Strings(matches)
	var users []desktopUser
	for _, dir := range matches {
		uid, err := strconv.Atoi(filepath.Base(dir))
		if err != nil || uid == 0 {
			continue
		}
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, "bus")); err != nil {
			continue
		}
		gid := 0
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			gid = int(st.Gid)
		}
		users = append(users, desktopUser{uid: uid, gid: gid, runtimeDir: dir})
	}
	return users
}

func startKWinBridge(u desktopUser) (*kwinBridge, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, kwinBridgeArg)
	cmd.Env = []string{
		"DBUS_SESSION_BUS_ADDRESS=unix:path=" + filepath.Join(u.runtimeDir, "bus"),
		"XDG_RUNTIME_DIR=" + u.runtimeDir,
	}
	cmd.Stderr = os.Stderr
	if os.Geteuid() == 0 {
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Credential: &syscall.Credential{Uid: uint32(u.uid), Gid: uint32(u.gid)},
		}
	}

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		stdinR.Close()
		stdinW.Close()
		return nil, err
	}
	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW

	if err := cmd.Start(); err != nil {
		stdinR.Close()
		stdinW.Close()
		stdoutR.Close()
		stdoutW.Close()
		return nil, err
	}
	// Parent keeps only the opposite ends.
	stdinR.Close()
	stdoutW.Close()

	b := &kwinBridge{
		cmd:    cmd,
		stdin:  stdinW,
		stdout: stdoutR,
		exitCh: make(chan struct{}),
	}
	go func() {
		_ = cmd.Wait()
		close(b.exitCh)
	}()

	readyCh := make(chan error, 1)
	go b.readLoop(readyCh)

	select {
	case r := <-readyCh:
		if r != nil {
			b.Close()
			return nil, r
		}
		return b, nil
	case <-time.After(5 * time.Second):
		b.Close()
		return nil, errors.New("timed out waiting for KWin helper to become ready")
	}
}

func (b *kwinBridge) readLoop(readyCh chan<- error) {
	sentReady := false
	send := func(err error) {
		if sentReady {
			return
		}
		sentReady = true
		readyCh <- err
	}

	dec := json.NewDecoder(bufio.NewReader(b.stdout))
	for {
		var msg kwinBridgeMessage
		if err := dec.Decode(&msg); err != nil {
			if !sentReady {
				send(fmt.Errorf("KWin helper: %w", err))
			} else if errors.Is(err, io.EOF) {
				log.Printf("KWin helper exited")
			} else {
				log.Printf("KWin helper output: %v", err)
			}
			return
		}
		switch msg.Type {
		case "ready":
			send(nil)
		case "update":
			b.mu.Lock()
			b.class, b.name = msg.Class, msg.Name
			b.mu.Unlock()
		case "error":
			if !sentReady {
				send(errors.New(msg.Error))
			} else {
				log.Printf("KWin helper error: %s", msg.Error)
			}
			return
		default:
			log.Printf("KWin helper sent unknown message type %q", msg.Type)
		}
	}
}
