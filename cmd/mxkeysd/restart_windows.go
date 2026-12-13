//go:build windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"time"
)

// restartProcess spawns a fresh detached mxkeysd and lets the caller
// exit; the update script never supervises, so the child must survive our
// exit — Start-Process-style detachment is exactly what a windowsgui
// child gets: no console coupling, parent death is irrelevant.
//
// Spawn runs on a helper goroutine with a hard 10s fuse: a wedged process
// can hang its OWN CreateProcess (observed 2026-12-07 20:23 win: healDump
// written, then silence — same pid minutes later, no child; the watchdog
// goroutine never returned). Returning a timeout lets main.go exit anyway
// instead of freezing forever; the MXKeysdKeepAlive scheduled task
// (installed by win-update.ps1) relaunches a dead mxkeysd within a minute
// even when this process cannot spawn anything at all.
func restartProcess(gen int) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	errc := make(chan error, 1)
	go func() {
		cmd := exec.Command(exe)
		cmd.Env = restartEnv(gen)
		errc <- cmd.Start()
	}()
	select {
	case err := <-errc:
		return err
	case <-time.After(10 * time.Second):
		return errors.New("CreateProcess hung; exiting for scheduled relaunch")
	}
}
