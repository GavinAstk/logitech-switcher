//go:build !darwin && !windows

package main

import (
	"os/exec"
	"path/filepath"
)

// Headless daemons (linux etc.): no tray, no login-item menu.
func shouldRunTray() bool { return false }

func loginSupported() bool { return false }
func loginStatus() int     { return -1 }
func loginSet(on bool) error {
	return nil
}

func grantVisible() bool { return false }
func grantNow() bool     { return true }

func openLog(path string) {
	exec.Command("xdg-open", filepath.Dir(path)).Run()
}
