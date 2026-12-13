//go:build windows

// Package rawin watches ALL mice via Windows raw input and invokes a
// callback whenever any of them shows real activity. The orchestrator uses
// it as the "user is on this machine" signal: an idle node sees mouse
// activity and requests the keyboard.
//
// Device identity is deliberately NOT filtered: swapping mice (or using a
// dock/KVM/trackpad-less laptop docked to one) must not require a config
// change or redeploy. Raw input delivers samples for every registered mouse
// usage, so the watcher simply reacts to whatever arrives.
//
// Every layer that can silently starve the callback is logged once at INFO:
// the device inventory at registration, the first WM_INPUT to arrive, the
// first sample that passes the activity filter, and pump termination. A
// trigger that "does nothing" must name its own layer of failure.
package rawin

import (
	"fmt"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

var (
	modUser32   = syscall.NewLazyDLL("user32.dll")
	modKernel32 = syscall.NewLazyDLL("kernel32.dll")

	procGetModuleHandleW        = modKernel32.NewProc("GetModuleHandleW")
	procRegisterClassExW        = modUser32.NewProc("RegisterClassExW")
	procCreateWindowExW         = modUser32.NewProc("CreateWindowExW")
	procDestroyWindow           = modUser32.NewProc("DestroyWindow")
	procDefWindowProcW          = modUser32.NewProc("DefWindowProcW")
	procGetMessageW             = modUser32.NewProc("GetMessageW")
	procTranslateMessage        = modUser32.NewProc("TranslateMessage")
	procDispatchMessageW        = modUser32.NewProc("DispatchMessageW")
	procRegisterRawInputDevices = modUser32.NewProc("RegisterRawInputDevices")
	procGetRawInputData         = modUser32.NewProc("GetRawInputData")
	procGetRawInputDeviceInfoW  = modUser32.NewProc("GetRawInputDeviceInfoW")
	procGetRawInputDeviceList   = modUser32.NewProc("GetRawInputDeviceList")
	procPostMessageW            = modUser32.NewProc("PostMessageW")
	procGetLastInputInfo        = modUser32.NewProc("GetLastInputInfo")
)

const (
	wmInput     = 0x00FF
	wmHeartbeat = 0x8001 // WM_APP: pump self-test, proves wndproc dispatches
	wmRebuild   = 0x8002 // WM_APP+1: watchdog escalates: recreate the window

	hwndMessage = ^(uintptr(2)) // HWND_MESSAGE == (HWND)-3

	ridInput       = 0x10000003 // RID_INPUT (rawinput.h) — NOT 0
	ridiDevicename = 0x20000007
	ridevInputsink = 0x00000100

	rimTypeMouse    = 0
	rimTypeKeyboard = 1

	usagePageGeneric = 1
	usageMouse       = 2
	usageKeyboard    = 6
)

// ---------------------------------------------------------------------------
// winapi structs
// ---------------------------------------------------------------------------

type rawInputDevice struct {
	UsagePage uint16
	Usage     uint16
	Flags     uint32
	Target    uintptr
}

type rawInputHeader struct {
	Type   uint32
	Size   uint32
	Device uintptr
	WParam uintptr
}

// rawDeviceListItem mirrors RAWINPUTDEVICELIST (amd64 layout: explicit tail
// pad so sizeof matches the C struct that cbSize must describe).
type rawDeviceListItem struct {
	Device uintptr
	Type   uint32
	_      uint32
}

// rawMouse mirrors RAWMOUSE with explicit padding so the Go layout matches
// the C layout on 386 and amd64 alike (usFlags + pad, union ulButtons,
// ulRawButtons, lLastX, lLastY, ulExtraInformation).
type rawMouse struct {
	Flags       uint16
	_           uint16 // alignment padding before the ulButtons union
	ButtonFlags uint16
	ButtonData  uint16
	RawButtons  uint32
	LastX       int32
	LastY       int32
	ExtraInfo   uint32
}

type wndClassEx struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     syscall.Handle
	HIcon         syscall.Handle
	HCursor       syscall.Handle
	HBackground   syscall.Handle
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       syscall.Handle
}

type msg struct {
	Hwnd    syscall.Handle
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      struct{ X, Y int32 }
}

// ---------------------------------------------------------------------------
// watcher state
// ---------------------------------------------------------------------------

// watcher owns the registration. Its mutable fields are touched only from
// the pump thread (the wndproc runs on the thread that created the window),
// so only the hwnd->watcher map needs locking.
type watcher struct {
	log        *slog.Logger
	onActivity func()

	hwnd           syscall.Handle
	inputSeen      atomic.Bool   // any WM_INPUT (mouse OR probe) reached wndproc
	beatSeen       atomic.Bool   // WM_APP heartbeat was dispatched
	pendingRebuild atomic.Bool   // watchdog escalated: recreate window on pump thread
	mouseSamples   atomic.Uint64 // mouse samples decoded
	kbdSamples     atomic.Uint64 // keyboard probe samples decoded
	rejects        atomic.Uint64 // WM_INPUT samples that could not be decoded
	firstInput     sync.Once     // once-per-process proof a mouse sample decoded
	firstProbe     sync.Once     // once-per-process proof keyboard probe arrived
	firstActive    sync.Once     // once-per-process proof activity passes
	firstReject    sync.Once     // once-per-process report of the decode failure
	lastFlags      uint16
	lastData       uint16
	haveSample     bool
}

var (
	watcherMu sync.Mutex
	watchers  = map[syscall.Handle]*watcher{} // hwnd -> watcher
	classOnce sync.Once
	classErr  error
)

func errnoOf(e error) syscall.Errno {
	if er, ok := e.(syscall.Errno); ok {
		return er
	}
	return 0
}

// ---------------------------------------------------------------------------
// public API
// ---------------------------------------------------------------------------

// Start registers raw input for every mouse and pumps a private message-only
// window on its own locked OS thread for the process lifetime. It returns
// once the window exists and registration succeeded. onActivity is called
// once per raw input sample that shows real movement (non-zero
// lLastX/lLastY) or a button/wheel state change versus the previous sample;
// zero-delta samples are dropped — they are locked-cursor noise.
func Start(log *slog.Logger, onActivity func()) error {
	if onActivity == nil {
		return fmt.Errorf("rawin: nil onActivity callback")
	}
	w := &watcher{log: log, onActivity: onActivity}
	ready := make(chan error, 1)
	go func() {
		// The window and its message loop must live on one thread: raw input
		// notifications are queued to the thread that created the target
		// window.
		runtime.LockOSThread()
		hwnd, err := w.setup()
		if err != nil {
			runtime.UnlockOSThread()
			ready <- err
			return
		}
		ready <- nil
		w.logInventory()
		go w.watchdog()
		w.selfTest(lastInputTick())
		w.pump(hwnd)
	}()
	return <-ready
}

// ---------------------------------------------------------------------------
// window + registration
// ---------------------------------------------------------------------------

func registerClass() error {
	classOnce.Do(func() {
		name, err := syscall.UTF16PtrFromString("MxSwitcherRawIn")
		if err != nil {
			classErr = err
			return
		}
		mod, _, _ := procGetModuleHandleW.Call(0)
		wc := wndClassEx{
			LpfnWndProc:   syscall.NewCallback(wndproc),
			HInstance:     syscall.Handle(mod),
			LpszClassName: name,
		}
		wc.CbSize = uint32(unsafe.Sizeof(wc))
		r, _, e := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
		if r == 0 {
			// ERROR_CLASS_ALREADY_EXISTS (1410) from a second Start is fine.
			if errnoOf(e) != 1410 {
				classErr = fmt.Errorf("RegisterClassExW: %v", errnoOf(e))
				return
			}
		}
	})
	return classErr
}

func (w *watcher) setup() (syscall.Handle, error) {
	if err := registerClass(); err != nil {
		return 0, err
	}
	name, err := syscall.UTF16PtrFromString("MxSwitcherRawIn")
	if err != nil {
		return 0, err
	}
	mod, _, _ := procGetModuleHandleW.Call(0)
	hwnd, _, e := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(name)),
		0, 0,
		0, 0, 0, 0,
		hwndMessage, // parent HWND_MESSAGE: message-only window
		0,
		mod,
		0,
	)
	if hwnd == 0 {
		return 0, fmt.Errorf("CreateWindowExW: %v", errnoOf(e))
	}
	h := syscall.Handle(hwnd)

	// Mouse = the trigger. Keyboard = a delivery probe only: it never
	// fires onActivity, but it gives the startup self-test a signal the
	// user can produce by simply typing (no mouse required).
	w.hwnd = h
	if err := w.registerDevices(); err != nil {
		procDestroyWindow.Call(hwnd)
		return 0, err
	}
	watcherMu.Lock()
	watchers[h] = w
	watcherMu.Unlock()
	return h, nil
}

// registerDevices (re)binds mouse+keyboard raw input to the window. Re-
// calling it is the documented cure when WM_INPUT delivery goes silent
// after sleep/resume; the kernel dedupes registrations per window.
func (w *watcher) registerDevices() error {
	rids := [...]rawInputDevice{
		{UsagePage: usagePageGeneric, Usage: usageMouse, Flags: ridevInputsink, Target: uintptr(w.hwnd)},
		{UsagePage: usagePageGeneric, Usage: usageKeyboard, Flags: ridevInputsink, Target: uintptr(w.hwnd)},
	}
	r, _, e := procRegisterRawInputDevices.Call(
		uintptr(unsafe.Pointer(&rids[0])), uintptr(len(rids)),
		uintptr(unsafe.Sizeof(rids[0])))
	if r == 0 {
		return fmt.Errorf("RegisterRawInputDevices: %v", errnoOf(e))
	}
	return nil
}

func (w *watcher) pump(hwnd syscall.Handle) {
	var m msg
	for {
		r, _, e := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			if int32(r) == -1 {
				w.log.Error("raw input pump: GetMessage failed, trigger dead", "err", errnoOf(e))
			} else {
				w.log.Warn("raw input pump: WM_QUIT, trigger dead")
			}
			watcherMu.Lock()
			delete(watchers, hwnd)
			watcherMu.Unlock()
			return
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))

		if w.pendingRebuild.Swap(false) {
			w.rebuild()
		}
	}
}

// rebuild recreates the message-only window and re-binds raw input to it.
// The last resort when a window goes input-sterile: re-registering devices
// on the same window sometimes fails to restart WM_INPUT delivery (observed
// on win: watchdog re-register fired 30s apart twice, samples stayed 0;
// a fresh window always healed). Must run on the pump thread.
func (w *watcher) rebuild() {
	old := w.hwnd
	procDestroyWindow.Call(uintptr(old))
	watcherMu.Lock()
	delete(watchers, old)
	watcherMu.Unlock()
	name, err := syscall.UTF16PtrFromString("MxSwitcherRawIn")
	if err != nil {
		w.log.Error("raw input rebuild: name failed", "err", err)
		return
	}
	mod, _, _ := procGetModuleHandleW.Call(0)
	hwnd, _, e := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(name)),
		0, 0,
		0, 0, 0, 0,
		hwndMessage,
		0,
		mod,
		0,
	)
	if hwnd == 0 {
		w.log.Error("raw input rebuild: CreateWindowExW failed, trigger dead", "err", errnoOf(e))
		return
	}
	w.hwnd = syscall.Handle(hwnd)
	watcherMu.Lock()
	watchers[w.hwnd] = w
	watcherMu.Unlock()
	if err := w.registerDevices(); err != nil {
		w.log.Error("raw input rebuild: re-register failed", "err", err)
		return
	}
	w.log.Warn("raw input watchdog: message window rebuilt and devices re-registered")
}

// ---------------------------------------------------------------------------
// wndproc + sample decoding
// ---------------------------------------------------------------------------

func wndproc(hwnd, mesg, wParam, lParam uintptr) uintptr {
	if mesg == wmInput {
		watcherMu.Lock()
		w := watchers[syscall.Handle(hwnd)]
		watcherMu.Unlock()
		if w != nil {
			w.inputSeen.Store(true)
			w.handleInput(lParam)
		}
		return 0
	}
	if mesg == wmRebuild {
		// Defer the actual rebuild to the pump loop: destroying the window
		// from inside its own wndproc is undefined enough to avoid; the
		// pump calls w.rebuild() on the same thread right after dispatch.
		watcherMu.Lock()
		w := watchers[syscall.Handle(hwnd)]
		watcherMu.Unlock()
		if w != nil {
			w.pendingRebuild.Store(true)
		}
		return 0
	}
	if mesg == wmHeartbeat {
		watcherMu.Lock()
		w := watchers[syscall.Handle(hwnd)]
		watcherMu.Unlock()
		if w != nil {
			w.checkBeat()
		}
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, mesg, wParam, lParam)
	return r
}

func (w *watcher) handleInput(rawInputPtr uintptr) {
	if rawInputPtr == 0 {
		w.rejects.Add(1)
		w.firstReject.Do(func() {
			w.log.Error("raw input: WM_INPUT carried a NULL hRawInput; nothing to decode")
		})
		return
	}
	// Two-call GetRawInputData: ask for the size, then pull the sample.
	// cbSizeHeader must be sizeof(RAWINPUTHEADER) or the call fails.
	const hdrSize = unsafe.Sizeof(rawInputHeader{})
	var size uint32
	_, _, e1 := procGetRawInputData.Call(rawInputPtr, ridInput, 0,
		uintptr(unsafe.Pointer(&size)), hdrSize)
	const cap = 512
	if size == 0 || uintptr(size) < hdrSize+16 || size > cap {
		w.rejects.Add(1)
		w.firstReject.Do(func() {
			w.log.Error("raw input: GetRawInputData size query rejected",
				"size", size, "hdrSize", uintptr(hdrSize), "err", errnoOf(e1))
		})
		return
	}
	var buf [cap]byte
	got, _, e2 := procGetRawInputData.Call(rawInputPtr, ridInput,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&size)), hdrSize)
	if got == 0 {
		w.rejects.Add(1)
		w.firstReject.Do(func() {
			w.log.Error("raw input: GetRawInputData copy failed",
				"size", size, "err", errnoOf(e2))
		})
		return
	}
	hdr := (*rawInputHeader)(unsafe.Pointer(&buf[0]))
	if hdr.Type == rimTypeKeyboard {
		// Probe sample: proves WM_INPUT delivery works. Never triggers.
		w.kbdSamples.Add(1)
		w.firstProbe.Do(func() {
			w.log.Info("raw input: keyboard probe sample arrived; delivery layer healthy")
		})
		return
	}
	if hdr.Type != rimTypeMouse {
		w.rejects.Add(1)
		w.firstReject.Do(func() {
			w.log.Error("raw input: unexpected raw input type", "type", hdr.Type)
		})
		return
	}
	w.mouseSamples.Add(1)
	m := (*rawMouse)(unsafe.Pointer(&buf[hdrSize]))
	w.firstInput.Do(func() {
		name := "unknown"
		if p, ok := devicePath(hdr.Device); ok {
			name = p
		}
		w.log.Info("raw input: first mouse sample decoded",
			"x", m.LastX, "y", m.LastY, "buttonFlags", m.ButtonFlags, "device", name)
	})

	// Activity: real movement this sample, or button/wheel state changed
	// since the previous sample. Zero-delta samples are locked-cursor noise.
	activity := m.LastX != 0 || m.LastY != 0 ||
		(w.haveSample && (m.ButtonFlags != w.lastFlags || m.ButtonData != w.lastData))
	w.lastFlags = m.ButtonFlags
	w.lastData = m.ButtonData
	w.haveSample = true
	if activity {
		w.firstActive.Do(func() {
			w.log.Info("raw input: activity passed filter, trigger firing",
				"x", m.LastX, "y", m.LastY)
		})
		w.onActivity()
	}
}

// devicePath resolves a raw-input device handle to its class path.
func devicePath(hDevice uintptr) (string, bool) {
	var chars uint32
	procGetRawInputDeviceInfoW.Call(hDevice, ridiDevicename, 0,
		uintptr(unsafe.Pointer(&chars)))
	if chars == 0 || chars > 4096 {
		return "", false
	}
	nameBuf := make([]uint16, chars)
	n, _, _ := procGetRawInputDeviceInfoW.Call(hDevice, ridiDevicename,
		uintptr(unsafe.Pointer(&nameBuf[0])), uintptr(unsafe.Pointer(&chars)))
	if n == 0 || uint32(n) > uint32(len(nameBuf)) {
		return "", false
	}
	return syscall.UTF16ToString(nameBuf[:n]), true
}

// logInventory dumps every mouse raw input can see: startup proof of what
// the trigger will react to. If the list is empty nothing can ever fire.
func (w *watcher) logInventory() {
	var count uint32
	cbSize := uint32(unsafe.Sizeof(rawDeviceListItem{}))
	procGetRawInputDeviceList.Call(0, uintptr(unsafe.Pointer(&count)), uintptr(cbSize))
	if count == 0 || count > 1024 {
		w.log.Warn("raw input: GetRawInputDeviceList enumeration failed", "count", count)
		return
	}
	list := make([]rawDeviceListItem, count)
	r, _, e := procGetRawInputDeviceList.Call(
		uintptr(unsafe.Pointer(&list[0])),
		uintptr(unsafe.Pointer(&count)),
		uintptr(cbSize))
	// Success returns the device count; only (UINT)-1 is an error.
	if int32(r) == -1 {
		w.log.Warn("raw input: GetRawInputDeviceList failed", "err", errnoOf(e))
		return
	}
	n := 0
	for _, it := range list {
		if it.Type != rimTypeMouse {
			continue
		}
		name := "unknown"
		if p, ok := devicePath(it.Device); ok {
			name = p
		}
		w.log.Info("raw input: watching mouse", "device", name)
		n++
	}
	if n == 0 {
		w.log.Warn("raw input: no mice visible; trigger cannot fire until one is connected")
	}
}

// selfTest proves, without any user cooperation, which layer is dead when
// the trigger stays silent: after 10s it posts WM_APP (proving wndproc
// dispatch), waits 2s more, then logs one verdict line combining the beat,
// WM_INPUT arrival, decoded-sample counters, and whether Windows saw ANY
// input system-wide (GetLastInputInfo). Type or move the mouse during
// those first 12 seconds and the verdict is conclusive on its own.
func (w *watcher) selfTest(startTick uint32) {
	go func() {
		time.Sleep(10 * time.Second)
		procPostMessageW.Call(uintptr(w.hwnd), wmHeartbeat, 0, 0)
		time.Sleep(2 * time.Second)
		beat := w.beatSeen.Load()
		input := w.inputSeen.Load()
		mouse, kbd, rej := w.mouseSamples.Load(), w.kbdSamples.Load(), w.rejects.Load()
		sysInput := lastInputTick() != startTick
		switch {
		case !beat:
			w.log.Error("raw input self-test: pump NOT dispatching messages; trigger dead",
				"input_seen", input)
		case mouse+kbd > 0:
			w.log.Info("raw input self-test: delivery healthy",
				"mouse_samples", mouse, "kbd_samples", kbd, "rejected", rej,
				"system_input_since_start", sysInput)
		case input:
			w.log.Error("raw input self-test: WM_INPUT arrives but EVERY sample failed to decode",
				"rejected", rej)
		case sysInput:
			w.log.Error("raw input self-test: Windows recorded input events but ZERO WM_INPUT reached this window; raw input delivery to this window is broken",
				"heartbeat", beat)
		default:
			w.log.Warn("raw input self-test: inconclusive, no input anywhere during first 12s; move a mouse or type and watch the next log lines")
		}
	}()
}

func (w *watcher) checkBeat() { w.beatSeen.Store(true) }

// lastInputTick returns GetLastInputInfo's system-wide last-input tick.
func lastInputTick() uint32 {
	var li struct {
		CbSize uint32
		DwTime uint32
	}
	li.CbSize = uint32(unsafe.Sizeof(li))
	procGetLastInputInfo.Call(uintptr(unsafe.Pointer(&li)))
	return li.DwTime
}

// watchdog guards against raw-input starvation in long-running processes:
// after sleep/resume the window can silently stop receiving WM_INPUT while
// the pump keeps blocking (user moves the mouse for 37 minutes, zero
// triggers, "switching stopped working until I restarted"). Proof of
// starvation: GetLastInputInfo says Windows recorded fresh input, but our
// decoded-sample counters did not move. Cure: prove the pump still
// dispatches (heartbeat), then re-register the devices. No fake
// TriggerSample nudge: a synthetic activity would swap the keyboard by
// itself; the user's next real movement flows through the healed hook.
func (w *watcher) watchdog() {
	const interval = 30 * time.Second
	lastTick := lastInputTick()
	lastSamples := w.mouseSamples.Load() + w.kbdSamples.Load()
	sterile := 0 // consecutive starved windows despite re-registration
	for {
		time.Sleep(interval)
		tick := lastInputTick()
		samples := w.mouseSamples.Load() + w.kbdSamples.Load()
		if tick != lastTick && samples == lastSamples {
			procPostMessageW.Call(uintptr(w.hwnd), wmHeartbeat, 0, 0)
			time.Sleep(500 * time.Millisecond)
			switch {
			case !w.beatSeen.Swap(false):
				w.log.Error("raw input watchdog: pump thread not dispatching; re-register cannot help")
			case sterile >= 1:
				// Re-registering the same window failed to restart delivery
				// (observed twice on win: warnings 30s apart, samples still
				// 0). Escalate: brand-new message window, fresh bindings.
				procPostMessageW.Call(uintptr(w.hwnd), wmRebuild, 0, 0)
				w.log.Warn("raw input watchdog: re-register ineffective; rebuilding message window")
				sterile = 0
			default:
				if err := w.registerDevices(); err != nil {
					w.log.Error("raw input watchdog: re-register failed", "err", err)
				} else {
					w.log.Warn("raw input watchdog: system input seen with zero samples delivered; re-registered devices")
					sterile++
				}
			}
		} else if samples != lastSamples {
			sterile = 0 // delivery alive again
		}
		lastTick = tick
		lastSamples = samples
	}
}
