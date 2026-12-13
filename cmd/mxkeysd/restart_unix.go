//go:build !windows

package main

import (
	"os"
	"syscall"
)

// restartProcess replaces this process in place (execve): same PID, same
// executable path and code signature — the macOS Input Monitoring grant
// is bound to this binary's identity, so a fresh child would be a whole
// new TCC principal; exec keeps the existing grant untouched. The
// .app-bundle login item relaunches nothing on exec because the PID and
// bundle stay intact.
func restartProcess(gen int) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return syscall.Exec(exe, os.Args, restartEnv(gen))
}
