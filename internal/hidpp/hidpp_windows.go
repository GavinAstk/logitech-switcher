//go:build windows

package hidpp

import (
	"fmt"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// Pure-Go HID++ 2.0 ChangeHost (feature 0x1814) over hid.dll/setupapi.dll,
// mirroring the proven macOS mxkb.c state machine: resolve the ChangeHost
// table index via IRoot.getFeature (never hardcoded), GetHostInfo
// (count=resp[4], current 0-based=resp[5]), SetCurrentHost(target) which is
// NEVER answered on success (the device leaves the bus) — silence is success.
// Device index 0xFF (BLE-direct) is tried before 0x00 (legacy receiver).

const (
	vidLogitech = 0x046D

	swID           = 0x0A
	featChangeHost = 0x1814
	ridLong        = 0x11
	rlen           = 20 // HID++ 2.0 long report: report id + 19 payload bytes

	usagePageVendor = 0xFF00
)

var (
	modHid      = syscall.NewLazyDLL("hid.dll")
	modSetupAPI = syscall.NewLazyDLL("setupapi.dll")
	modKernel32 = syscall.NewLazyDLL("kernel32.dll")

	procHidDGetHidGuid        = modHid.NewProc("HidD_GetHidGuid")
	procHidDGetAttributes     = modHid.NewProc("HidD_GetAttributes")
	procHidDGetProductString  = modHid.NewProc("HidD_GetProductString")
	procHidDSetOutputReport   = modHid.NewProc("HidD_SetOutputReport")
	procHidDFlushQueue        = modHid.NewProc("HidD_FlushQueue")
	procHidDGetPreparsedData  = modHid.NewProc("HidD_GetPreparsedData")
	procHidDFreePreparsedData = modHid.NewProc("HidD_FreePreparsedData")
	procHidPGetCaps           = modHid.NewProc("HidP_GetCaps")

	procSetupDiGetClassDevs          = modSetupAPI.NewProc("SetupDiGetClassDevsW")
	procSetupDiEnumDeviceInterfaces  = modSetupAPI.NewProc("SetupDiEnumDeviceInterfaces")
	procSetupDiGetDeviceInterfaceDtl = modSetupAPI.NewProc("SetupDiGetDeviceInterfaceDetailW")
	procSetupDiDestroyDeviceInfoList = modSetupAPI.NewProc("SetupDiDestroyDeviceInfoList")

	procCreateFileW         = modKernel32.NewProc("CreateFileW")
	procCloseHandle         = modKernel32.NewProc("CloseHandle")
	procReadFile            = modKernel32.NewProc("ReadFile")
	procWriteFile           = modKernel32.NewProc("WriteFile")
	procGetOverlappedResult = modKernel32.NewProc("GetOverlappedResult")
	procCancelIoEx          = modKernel32.NewProc("CancelIoEx")
	procCreateEventW        = modKernel32.NewProc("CreateEventW")
	procWaitForSingleObject = modKernel32.NewProc("WaitForSingleObject")
)

const (
	fileShareRW     = syscall.FILE_SHARE_READ | syscall.FILE_SHARE_WRITE
	fileFlagOverlap = 0x40000000 // FILE_FLAG_OVERLAPPED

	digcfPresent         = 0x00000002
	digcfDeviceInterface = 0x00000010

	waitObject0   = 0x00000000
	invalidHandle = ^uintptr(0)
)

// errnoOf converts the error interface returned by LazyProc.Call back to a
// syscall.Errno (0 when the call did not set one).
func errnoOf(e error) syscall.Errno {
	if er, ok := e.(syscall.Errno); ok {
		return er
	}
	return 0
}

// ---------------------------------------------------------------------------
// diagnostics (last matched product name + last internal error)
// ---------------------------------------------------------------------------

var (
	diagMu     sync.Mutex
	lastName   string
	lastErrStr string
)

func setErr(format string, args ...any) {
	diagMu.Lock()
	lastErrStr = fmt.Sprintf(format, args...)
	diagMu.Unlock()
}

func clearErr() {
	diagMu.Lock()
	lastErrStr = ""
	diagMu.Unlock()
}

func setMatchName(name string) {
	diagMu.Lock()
	lastName = name
	diagMu.Unlock()
}

// LastDetectedName is the product name of the last matched device
// (diagnostics; e.g. "MX KEYS S").
func LastDetectedName() string {
	diagMu.Lock()
	defer diagMu.Unlock()
	return lastName
}

// LastErr is the last internal error string ("" on success).
func LastErr() string {
	diagMu.Lock()
	defer diagMu.Unlock()
	return lastErrStr
}

// ---------------------------------------------------------------------------
// winapi structs
// ---------------------------------------------------------------------------

type hidAttributes struct {
	Size          uint32
	VendorID      uint16
	ProductID     uint16
	VersionNumber uint16
}

// hidpCaps is the prefix of HIDD_CAPS we need (top-level usage page).
type hidpCaps struct {
	UsagePage               uint16
	Usage                   uint16
	InputReportByteLength   uint16
	OutputReportByteLength  uint16
	FeatureReportByteLength uint16
}

type spDeviceInterfaceData struct {
	Size               uint32
	InterfaceClassGuid syscall.GUID
	Flags              uint32
	Reserved           uintptr
}

// ---------------------------------------------------------------------------
// device
// ---------------------------------------------------------------------------

// Device drives one Easy-Switch keyboard seen on this machine.
type Device struct {
	needle string

	mu      sync.Mutex
	present bool
	miss    int // consecutive absent enumerations
}

// NewDevice matches a Logitech product by case-insensitive product-name
// substring (e.g. "MX KEYS").
func NewDevice(nameSubstring string) *Device {
	return &Device{needle: nameSubstring}
}

// ---------------------------------------------------------------------------
// enumeration
// ---------------------------------------------------------------------------

type hidPath struct {
	path      string
	usagePage uint16
}

func hidGuid() syscall.GUID {
	var g syscall.GUID
	procHidDGetHidGuid.Call(uintptr(unsafe.Pointer(&g)))
	return g
}

func createFile(path string, access, share, flags uint32) (syscall.Handle, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	h, _, e := procCreateFileW.Call(
		uintptr(unsafe.Pointer(p)),
		uintptr(access), uintptr(share), 0,
		uintptr(syscall.OPEN_EXISTING), uintptr(flags), 0,
	)
	if h == invalidHandle || h == 0 {
		if errno := errnoOf(e); errno != 0 {
			return 0, errno
		}
		return 0, syscall.ERROR_ACCESS_DENIED
	}
	return syscall.Handle(h), nil
}

func closeHandle(h syscall.Handle) {
	procCloseHandle.Call(uintptr(h))
}

func productString(h syscall.Handle) string {
	var buf [512]uint16
	r, _, _ := procHidDGetProductString.Call(
		uintptr(h), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)*2))
	if r == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf[:])
}

func attributes(h syscall.Handle) (vid uint16, ok bool) {
	var a hidAttributes
	a.Size = uint32(unsafe.Sizeof(a))
	r, _, _ := procHidDGetAttributes.Call(uintptr(h), uintptr(unsafe.Pointer(&a)))
	if r == 0 {
		return 0, false
	}
	return a.VendorID, true
}

// usagePageOf returns the top-level collection usage page of this handle
// (0xFF00 marks the vendor HID++ collection), or 0 when caps fail.
func usagePageOf(h syscall.Handle) uint16 {
	var prep uintptr
	r, _, _ := procHidDGetPreparsedData.Call(uintptr(h), uintptr(unsafe.Pointer(&prep)))
	if r == 0 || prep == 0 {
		return 0
	}
	defer procHidDFreePreparsedData.Call(prep)
	var caps hidpCaps
	r, _, _ = procHidPGetCaps.Call(prep, uintptr(unsafe.Pointer(&caps)))
	if r == 0 {
		return 0
	}
	return caps.UsagePage
}

// mxKeysBLEPIDs are the BLE product IDs MX Keys keyboards advertise in
// their GATT instance path (B378 = MX Keys S, B369 = MX Keys, B36A = Mini).
// Windows synthesizes these paths as ..._VID&02046D_PID&B378_....
var mxKeysBLEPIDs = []string{"PID&B378", "PID&B369", "PID&B36A"}

func isMXKeysBLEPath(path string) bool {
	up := strings.ToUpper(path)
	if !strings.Contains(up, "1812") {
		return false // only BLE GATT HID paths lack the product string
	}
	for _, pid := range mxKeysBLEPIDs {
		if strings.Contains(up, pid) {
			return true
		}
	}
	return false
}

// enumerate returns every present Logitech interface whose product name
// contains needle (case-insensitive), vendor-collection (usage page 0xFF00)
// paths first so callers prefer the HID++ collection when several interfaces
// share the product name.
func enumerate(needle string) ([]hidPath, error) {
	guid := hidGuid()
	set, _, e1 := procSetupDiGetClassDevs.Call(
		uintptr(unsafe.Pointer(&guid)), 0, 0,
		uintptr(digcfPresent|digcfDeviceInterface))
	if set == invalidHandle || set == 0 {
		return nil, fmt.Errorf("SetupDiGetClassDevs: %v", errnoOf(e1))
	}
	defer procSetupDiDestroyDeviceInfoList.Call(set)

	upper := strings.ToUpper(needle)
	var out, rest []hidPath
	for i := uint32(0); ; i++ {
		var ifd spDeviceInterfaceData
		ifd.Size = uint32(unsafe.Sizeof(ifd))
		r, _, _ := procSetupDiEnumDeviceInterfaces.Call(set, 0,
			uintptr(unsafe.Pointer(&guid)), uintptr(i), uintptr(unsafe.Pointer(&ifd)))
		if r == 0 {
			break // ERROR_NO_MORE_ITEMS
		}
		path, ok := interfaceDetail(set, &ifd)
		if !ok {
			continue
		}
		// Access 0: enumeration only reads metadata and never competes with
		// applications holding the device open.
		h, err := createFile(path, 0, fileShareRW, 0)
		if err != nil {
			continue
		}
		vid, ok := attributes(h)
		name := productString(h)
		usage := usagePageOf(h)
		closeHandle(h)
		if !ok || vid != vidLogitech {
			continue
		}
		if name == "" && isMXKeysBLEPath(path) {
			// BLE GATT collections carry no product string; the instance
			// path encodes the PID (VID&02046D_PID&B378) — trust that.
			name = needle
		}
		if !strings.Contains(strings.ToUpper(name), upper) {
			continue
		}

		setMatchName(name)
		p := hidPath{path: path, usagePage: usage}
		if usage == usagePageVendor {
			out = append(out, p)
		} else {
			rest = append(rest, p)
		}
	}
	return append(out, rest...), nil
}

func interfaceDetail(set uintptr, ifd *spDeviceInterfaceData) (string, bool) {
	var req uint32
	procSetupDiGetDeviceInterfaceDtl.Call(set, uintptr(unsafe.Pointer(ifd)),
		0, 0, uintptr(unsafe.Pointer(&req)), 0)
	if req == 0 {
		return "", false
	}
	buf := make([]byte, req)
	// cbSize is sizeof(SP_DEVICE_INTERFACE_DETAIL_DATA_W) = 8 on 64-bit,
	// 4 on 32-bit — NOT the buffer length.
	cb := uint32(4)
	if unsafe.Sizeof(uintptr(0)) == 8 {
		cb = 8
	}
	*(*uint32)(unsafe.Pointer(&buf[0])) = cb
	r, _, _ := procSetupDiGetDeviceInterfaceDtl.Call(set,
		uintptr(unsafe.Pointer(ifd)), uintptr(unsafe.Pointer(&buf[0])),
		uintptr(req), uintptr(unsafe.Pointer(&req)), 0)
	if r == 0 || req <= 4 {
		return "", false
	}
	words := unsafe.Slice((*uint16)(unsafe.Pointer(&buf[4])), (req-4)/2)
	return syscall.UTF16ToString(words), true
}

// ---------------------------------------------------------------------------
// HID++ transport over one open handle
// ---------------------------------------------------------------------------

// openWork opens a path for report I/O with overlapped reads so replies honour
// a timeout.
func openWork(path string) (syscall.Handle, error) {
	return createFile(path, syscall.GENERIC_READ|syscall.GENERIC_WRITE,
		fileShareRW, fileFlagOverlap)
}

// writeReport sends one long output report: buf[0]=0x11 then the 19 payload
// bytes. HidD_SetOutputReport first, plain WriteFile as fallback.
func writeReport(h syscall.Handle, frame *[rlen]byte) error {
	var out [rlen + 1]byte
	out[0] = ridLong
	copy(out[1:], frame[1:])
	r, _, _ := procHidDSetOutputReport.Call(uintptr(h),
		uintptr(unsafe.Pointer(&out[0])), uintptr(len(out)))
	if r != 0 {
		return nil
	}
	var done uint32
	wr, _, e := procWriteFile.Call(uintptr(h),
		uintptr(unsafe.Pointer(&out[0])), uintptr(len(out)),
		uintptr(unsafe.Pointer(&done)), 0)
	if wr == 0 {
		return errnoOf(e)
	}
	return nil
}

// readReport reads one input report with a timeout; ok=false means silence.
// MX BLE links may deliver 64-byte reports, so the frame is located by its
// 0x11 report id after any leading padding.
func readReport(h syscall.Handle, timeoutMs uint32) (*[rlen]byte, bool) {
	var raw [64]byte
	var ov syscall.Overlapped
	ev, _, _ := procCreateEventW.Call(0, 0, 0, 0) // auto-reset, initial nonsignaled
	if ev == 0 || ev == invalidHandle {
		return nil, false
	}
	defer closeHandle(syscall.Handle(ev))
	ov.HEvent = syscall.Handle(ev)

	var done uint32
	r, _, e := procReadFile.Call(uintptr(h),
		uintptr(unsafe.Pointer(&raw[0])), uintptr(len(raw)),
		uintptr(unsafe.Pointer(&done)), uintptr(unsafe.Pointer(&ov)))
	if r == 0 {
		if errnoOf(e) != syscall.ERROR_IO_PENDING {
			return nil, false
		}
		w, _, _ := procWaitForSingleObject.Call(ev, uintptr(timeoutMs))
		if w != waitObject0 {
			// Cancel and drain so the overlapped buffer is not written after
			// this frame returns.
			procCancelIoEx.Call(uintptr(h), uintptr(unsafe.Pointer(&ov)))
			var drain uint32
			procGetOverlappedResult.Call(uintptr(h), uintptr(unsafe.Pointer(&ov)),
				uintptr(unsafe.Pointer(&drain)), 1)
			return nil, false
		}
	}
	if !getOverlappedResult(h, &ov, &done) || done == 0 {
		return nil, false
	}
	data := raw[:done]
	off := 0
	for off < len(data) && data[off] != ridLong {
		off++
	}
	if off >= len(data) {
		return nil, false
	}
	var f [rlen]byte
	copy(f[:], data[off:])
	return &f, true
}

func getOverlappedResult(h syscall.Handle, ov *syscall.Overlapped, done *uint32) bool {
	r, _, _ := procGetOverlappedResult.Call(uintptr(h),
		uintptr(unsafe.Pointer(ov)), uintptr(unsafe.Pointer(done)), 1)
	return r != 0
}

// exchange sends one long report and waits for a reply echoing the device
// index and swId ([1] echo and [3]&0x0F echo). Timeout means no reply.
func exchange(h syscall.Handle, req *[rlen]byte, resp *[rlen]byte, timeoutMs uint32) bool {
	procHidDFlushQueue.Call(uintptr(h))
	if err := writeReport(h, req); err != nil {
		setErr("write: %v", err)
		return false
	}
	deadline := time.Now().Add(time.Duration(timeoutMs) * time.Millisecond)
	for {
		remain := time.Until(deadline)
		if remain <= 0 {
			setErr("HID++ reply timeout")
			return false
		}
		ms := uint32(remain / time.Millisecond)
		if ms == 0 {
			ms = 1
		}
		f, ok := readReport(h, ms)
		if !ok {
			continue
		}
		if f[1] != req[1] || (f[3]&0x0F) != (req[3]&0x0F) {
			continue
		}
		*resp = *f
		return true
	}
}

// resolveChangeHost asks IRoot (table index 0) getFeature(0x1814) on devidx
// and returns the firmware-specific table index.
func resolveChangeHost(h syscall.Handle, devidx uint8) (uint8, error) {
	var req [rlen]byte
	req[0] = ridLong
	req[1] = devidx
	req[2] = 0x00 // IRoot is always table index 0
	req[3] = (0 << 4) | swID
	req[4] = featChangeHost >> 8
	req[5] = featChangeHost & 0xFF
	var resp [rlen]byte
	if !exchange(h, &req, &resp, 500) {
		return 0, fmt.Errorf("resolve: %s", LastErr())
	}
	if resp[2] == 0xFF {
		return 0, fmt.Errorf("device error code %d", resp[5])
	}
	if resp[4] == 0 {
		return 0, fmt.Errorf("no ChangeHost feature")
	}
	return resp[4], nil
}

// openResolve opens the first candidate path that answers getFeature(0x1814),
// trying device index 0xFF then 0x00 on every path (BLE-direct vs legacy).
// The caller owns the returned handle.
func openResolve(paths []hidPath) (syscall.Handle, uint8, uint8, bool) {
	for _, p := range paths {
		h, err := openWork(p.path)
		if err != nil {
			continue
		}
		for _, di := range []uint8{0xFF, 0x00} {
			idx, err := resolveChangeHost(h, di)
			if err == nil {
				return h, idx, di, true
			}
			if strings.Contains(err.Error(), "write:") {
				break // dead handle: try the next path
			}
			// soft failures (no feature / error code / timeout) try next devidx
		}
		closeHandle(h)
	}
	return 0, 0, 0, false
}

// ---------------------------------------------------------------------------
// public operations
// ---------------------------------------------------------------------------

// Present reports whether the keyboard is enumerated on this host right now.
// A query/enumeration error keeps the last known state; only two consecutive
// absent enumerations flip it to false, so presence never flaps on one glitch.
func (d *Device) Present() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	clearErr()
	paths, err := enumerate(d.needle)
	if err != nil {
		setErr("present: %v", err)
		return d.present // keep last good
	}
	if len(paths) > 0 {
		d.present = true
		d.miss = 0
		return true
	}
	d.miss++
	if d.miss >= 2 {
		d.present = false
	}
	return d.present
}

// CurrentHost returns the 0-based channel index this keyboard is on, per the
// device itself (GetHostInfo). Only meaningful while present.
func (d *Device) CurrentHost() (int, bool) {
	clearErr()
	paths, err := enumerate(d.needle)
	if err != nil {
		setErr("current: %v", err)
		return 0, false
	}
	if len(paths) == 0 {
		setErr("no device matching '%s'", d.needle)
		return 0, false
	}
	h, fidx, devIdx, ok := openResolve(paths)
	if !ok {
		setErr("could not resolve ChangeHost on any device index")
		return 0, false
	}
	defer closeHandle(h)

	var req [rlen]byte
	req[0] = ridLong
	req[1] = devIdx
	req[2] = fidx
	req[3] = (0 << 4) | swID // GetHostInfo: [4]=count [5]=current (0-based)
	var resp [rlen]byte
	if !exchange(h, &req, &resp, 500) {
		return 0, false
	}
	if resp[2] == 0xFF {
		setErr("device error code %d", resp[5])
		return 0, false
	}
	clearErr()
	return int(resp[5]), true
}

// Push sends SetCurrentHost(target). No reply ever arrives on success (the
// device leaves the bus mid-transaction): write, listen briefly for an error
// frame, and treat silence as success.
func (d *Device) Push(target int) error {
	clearErr()
	paths, err := enumerate(d.needle)
	if err != nil {
		return fmt.Errorf("push: %v", err)
	}
	if len(paths) == 0 {
		return fmt.Errorf("no device matching '%s'", d.needle)
	}
	h, fidx, devIdx, ok := openResolve(paths)
	if !ok {
		return fmt.Errorf("could not resolve ChangeHost on any device index")
	}
	defer closeHandle(h)

	var req [rlen]byte
	req[0] = ridLong
	req[1] = devIdx
	req[2] = fidx
	req[3] = (1 << 4) | swID // SetCurrentHost(target)
	req[4] = uint8(target)

	if err := writeReport(h, &req); err != nil {
		return fmt.Errorf("push: write failed: %v", err)
	}
	deadline := time.Now().Add(300 * time.Millisecond)
	for {
		remain := time.Until(deadline)
		if remain <= 0 {
			return nil // silence == success
		}
		ms := uint32(remain / time.Millisecond)
		if ms == 0 {
			ms = 1
		}
		f, ok := readReport(h, ms)
		if !ok {
			continue
		}
		if f[1] != req[1] || (f[3]&0x0F) != (req[3]&0x0F) {
			continue
		}
		if f[2] == 0xFF {
			return fmt.Errorf("device error code %d", f[5])
		}
		return nil // unexpected non-error echo: still a success
	}
}

// TCCState has no Windows analogue (no Input Monitoring gate); reports 0
// ("granted") so probe output stays meaningful.
func TCCState() int { return 0 }
