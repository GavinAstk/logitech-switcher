//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// A plain exe always deserves its status icon, diagnostics included.
func shouldRunTray() bool { return true }

// Autostart = a shortcut in the per-user Startup folder: zero elevation,
// zero dependencies (schtasks ONLOGON from a limited token demands cached
// credentials and fails as a plain user). A stale scheduled task from the
// old install-windows.ps1 is removed on enable so the app never starts
// twice at logon.
const winTaskName = "mxkeysd"

func loginSupported() bool { return true }

func startupLink() string {
	appdata := os.Getenv("APPDATA")
	if appdata == "" {
		return ""
	}
	return filepath.Join(appdata, "Microsoft", "Windows",
		"Start Menu", "Programs", "Startup", "mxkeysd.lnk")
}

func loginStatus() int {
	if _, err := os.Stat(startupLink()); err == nil {
		return 1
	}
	return 0
}

func loginSet(on bool) error {
	link := startupLink()
	if !on {
		if err := os.Remove(link); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	ps := fmt.Sprintf(
		"$s=(New-Object -ComObject WScript.Shell).CreateShortcut('%s');"+
			"$s.TargetPath='%s';$s.WorkingDirectory='%s';$s.Save()",
		link, exe, filepath.Dir(exe))
	if err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", ps).Run(); err != nil {
		return err
	}
	// supersede any legacy scheduled task silently
	_ = exec.Command("schtasks", "/Delete", "/TN", winTaskName, "/F").Run()
	return nil
}

func grantVisible() bool { return false }
func grantNow() bool     { return true }

func openLog(path string) {
	exec.Command("explorer", filepath.Dir(path)).Run()
}
