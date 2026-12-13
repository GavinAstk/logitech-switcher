//go:build darwin

// Package hidpp implements the MX Keys HID++ ChangeHost transport. On macOS
// this is cgo over IOKit (mxkb.c). The Windows implementation is pure Go
// over hid.dll and lives in hidpp_windows.go.
package hidpp

/*
#cgo CFLAGS: -Wall
#cgo LDFLAGS: -framework CoreFoundation -framework IOKit
#include <stdlib.h>
#include "mxkb.h"
*/
import "C"

import (
	"errors"
	"sync"
	"unsafe"
)

// mxkb.c has process-global state (device manager, last error/name) and one
// keyboard on the bus: concurrent calls interleave HID++ exchanges and
// steal each other's replies. Serialize like the Windows implementation.
var hidMu sync.Mutex

// Device drives one Easy-Switch keyboard seen on this machine.
type Device struct{ needle string }

func NewDevice(nameSubstring string) *Device {
	return &Device{needle: nameSubstring}
}

func cstr(s string) *C.char { return C.CString(s) }

// Present reports whether the keyboard is enumerated on this host right now.
// An IOHIDManager permission failure maps to "not present" plus a log-worthy
// error string; the node's presence debounce keeps us from flapping.
func (d *Device) Present() bool {
	hidMu.Lock()
	defer hidMu.Unlock()
	cs := cstr(d.needle)
	defer C.free(unsafe.Pointer(cs))
	return C.mx_present(cs) == 1
}

// CurrentHost returns the 0-based channel index this keyboard is on, per the
// device itself (GetHostInfo). Only meaningful while present.
func (d *Device) CurrentHost() (int, bool) {
	hidMu.Lock()
	defer hidMu.Unlock()
	cs := cstr(d.needle)
	defer C.free(unsafe.Pointer(cs))
	var cur, count C.int
	if C.mx_current_host(cs, &cur, &count) != 0 {
		return 0, false
	}
	return int(cur), true
}

// Push sends SetCurrentHost(target). No reply ever arrives on success (the
// device leaves the bus); errors here mean the write itself failed.
func (d *Device) Push(target int) error {
	hidMu.Lock()
	defer hidMu.Unlock()
	cs := cstr(d.needle)
	defer C.free(unsafe.Pointer(cs))
	if C.mx_push(cs, C.int(target)) != 0 {
		return errors.New(C.GoString(C.mx_last_err()))
	}
	return nil
}

// LastDetectedName is the product name of the last matched device
// (diagnostics; e.g. "MX KEYS S").
func LastDetectedName() string { return C.GoString(C.mx_last_name()) }

// LastErr is the C-layer error string from the failed call ("" on success).
func LastErr() string { return C.GoString(C.mx_last_err()) }

// TCCState is this binary's Input Monitoring verdict (IOHIDAccessType):
// 0 granted, 1 denied, 2 unknown (first open will prompt).
func TCCState() int { return int(C.mx_tcc_state()) }

// TCCRequest interactively prompts for Input Monitoring (only when no
// verdict exists yet) and reports whether access was granted.
func TCCRequest() bool { return C.mx_tcc_request() == 1 }
