//go:build darwin

package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/GavinAstk/logitech-switcher/internal/hidpp"
	"github.com/GavinAstk/logitech-switcher/internal/trackpad"
)

// Hypothesis under test: opening the IOHIDManager (Input Monitoring) in the
// same process suppresses MultitouchSupport contact delivery. Pure-C probe
// with HID open showed frames=0; without HID, frames flowed. -mtonly skips
// every hidpp call so the cgo MT path is tested in isolation.
func main() {
	mtOnly := flag.Bool("mtonly", false, "skip all hidpp/HID work; trackpad only")
	flag.Parse()

	trackpad.OnTouch = func() { fmt.Println("TOUCH EDGE") }
	if err := trackpad.Start(); err != nil {
		fmt.Println("trackpad start failed:", err)
		return
	}
	time.Sleep(300 * time.Millisecond)

	if !*mtOnly {
		d := hidpp.NewDevice("MX KEYS")
		fmt.Println("present:", d.Present(), "err:", hidpp.LastErr())
		fmt.Println("name:", hidpp.LastDetectedName())
		if h, ok := d.CurrentHost(); ok {
			fmt.Println("current host index (0-based):", h)
		}
	}

	fmt.Println(">>> watching: touch the trackpad repeatedly for 15s <<<")
	for i := 0; i < 15; i++ {
		time.Sleep(time.Second)
		f, c := trackpad.Stats()
		n, rc := trackpad.Diag()
		fmt.Printf("t=%ds frames=%d contacts=%d ndev=%d rc=%d\n", i+1, f, c, n, rc)
	}
	os.Exit(0)
}
