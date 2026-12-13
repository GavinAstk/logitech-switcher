//go:build !darwin && !windows

package hidpp

import "errors"

// Device is a no-op placeholder so the daemon still compiles on unsupported
// platforms; every operation reports absence.
type Device struct{ needle string }

func NewDevice(nameSubstring string) *Device { return &Device{needle: nameSubstring} }

func (d *Device) Present() bool { return false }

func (d *Device) CurrentHost() (int, bool) { return 0, false }

func (d *Device) Push(target int) error {
	return errors.New("hidpp: unsupported platform")
}

// TCCState reports 2 (not applicable) on unsupported platforms.
func TCCState() int { return 2 }

// TCCRequest has no non-macOS analogue (no Input Monitoring gate).
func TCCRequest() bool { return true }

func LastDetectedName() string { return "" }

func LastErr() string { return "hidpp: unsupported platform" }
