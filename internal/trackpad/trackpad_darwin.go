//go:build darwin

// Package trackpad emits "finger touched down" edges from any multitouch
// device via the private MultitouchSupport framework (dlopen'd at runtime;
// no SDK stubs, no extra TCC grant — it is not an input-monitoring API).
package trackpad

/*
#cgo CFLAGS: -Wall
#cgo LDFLAGS: -ldl -framework ApplicationServices
#include "mt.h"
*/
import "C"

// OnTouch is called from the MT worker thread on each debounced touch-down
// edge. The node wires it to TriggerSample(time.Now()).
var OnTouch func()

//export goOnTouch
func goOnTouch() {
	if OnTouch != nil {
		OnTouch()
	}
}

// Start begins listening. Returns an error if the framework is unavailable.
func Start() error {
	if C.mt_watch_start() != 0 {
		return &TrackpadError{msg: C.GoString(C.mt_last_err())}
	}
	return nil
}

// Stats returns raw callback frame counts (diagnostics).
func Stats() (frames, contacts int64) {
	var f, c C.long
	C.mt_stats(&f, &c)
	return int64(f), int64(c)
}

// Diag returns MT device count and last MTDeviceStart rc (diagnostics).
func Diag() (ndev, startRC int) {
	var n, r C.int
	C.mt_diag(&n, &r)
	return int(n), int(r)
}

// Park blocks the current OS thread in a CF runloop. Use with
// MT_DIAG_MAIN + runtime.LockOSThread to replicate the pure-C layout.
func Park() { C.mt_run_main_loop() }

// TrackpadError reports a MultitouchSupport bootstrap failure.
type TrackpadError struct{ msg string }

func (e *TrackpadError) Error() string { return "trackpad: " + e.msg }
