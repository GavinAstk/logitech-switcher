//go:build darwin

package main

import (
	"os/exec"

	"github.com/GavinAstk/logitech-switcher/internal/hidpp"
)

// The tray belongs to the GUI app experience; CLI/diagnostic invocations
// (-probe/-grant) and non-bundle runs never show one.
func shouldRunTray() bool { return inAppBundle() }

func loginSupported() bool { return true }

func loginStatus() int { return loginStatusPlatform() }

func loginSet(on bool) error {
	if on {
		return loginRegisterPlatform()
	}
	return loginUnregisterPlatform()
}

func grantVisible() bool { return true }

// grantNow re-asks TCC. macOS only ever prompts while the verdict is
// "unknown"; once decided this just reports the current state.
func grantNow() bool { return hidpp.TCCRequest() }

func openLog(path string) { exec.Command("open", "-R", path).Run() }
