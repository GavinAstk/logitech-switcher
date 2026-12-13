package main

// App-style first-run bootstrap: when launched as a .app bundle (Finder or
// Login Item), this process IS its own TCC principal, so IOHIDRequestAccess
// shows the normal "mxkeysd wants to receive input…" prompt — no settings
// panel, no sudo. Login-item registration goes through SMAppService, the
// same API commercial apps use.

/*
#cgo LDFLAGS: -framework ServiceManagement -framework Foundation
#include <stdlib.h>
// mx_loginitem_register: SMAppService mainApp register.
// Returns SMAppServiceStatus (1=enabled, 2=requiresApproval) or -1 on
// error with *errOut holding a strdup'd message.
extern int mx_loginitem_register(const char **errOut);
extern int mx_loginitem_status(void);
extern int mx_loginitem_unregister(const char **errOut);
int mx_isatty(void);
int mx_dup2(int from, int to);
*/
import "C"

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unsafe"

	"github.com/GavinAstk/logitech-switcher/internal/hidpp"
)

func registerLoginItem(log *slog.Logger) {
	if err := loginRegisterPlatform(); err != nil {
		log.Warn("login item registration", "err", err)
		return
	}
	log.Info("login item registered (SMAppService)")
}

// loginRegisterPlatform registers the app as a login item (SMAppService,
// idempotent). A requiresApproval status is not an error — the user just
// still needs to tick it under System Settings → Login Items.
func loginRegisterPlatform() error {
	var cs *C.char
	rc := C.mx_loginitem_register(&cs)
	msg := ""
	if cs != nil {
		msg = C.GoString(cs)
		C.free(unsafe.Pointer(cs))
	}
	switch rc {
	case 1:
		return nil
	case 2:
		return errors.New("needs manual approval: System Settings → General → Login Items → enable mxkeysd")
	default:
		return errors.New(msg)
	}
}

func loginStatusPlatform() int { return int(C.mx_loginitem_status()) }

func loginUnregisterPlatform() error {
	var cs *C.char
	rc := C.mx_loginitem_unregister(&cs)
	msg := ""
	if cs != nil {
		msg = C.GoString(cs)
		C.free(unsafe.Pointer(cs))
	}
	if rc != 0 {
		return errors.New(msg)
	}
	return nil
}

// stdioIsTerminal reports whether stdout is a real terminal (see main.go:
// only redirected stdio is routed through logPipe).
func stdioIsTerminal() bool { return C.mx_isatty() == 1 }

// redirectStdioToFile points stdout/stderr at a log file (Finder-launched
// apps get /dev/null stdio). No-op when running from a terminal (stdout is
// a tty).
func redirectStdioToFile(path string) {
	if C.mx_isatty() == 1 {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	C.mx_dup2(C.int(f.Fd()), 1)
	C.mx_dup2(C.int(f.Fd()), 2)
	f.Close()
}

func openInputMonitoringPane() {
	exec.Command("open",
		"x-apple.systempreferences:com.apple.preference.security?Privacy_ListenEvent").Run()
}

// inAppBundle reports whether this process was launched from inside a
// .app bundle (Finder / Spotlight / login item). Only then is it its own
// TCC principal worth prompting; a terminal run charges the terminal app.
func inAppBundle() bool {
	exe, err := os.Executable()
	return err == nil && strings.Contains(exe, ".app/Contents/MacOS/")
}

// platformBootstrap runs before config load: guarantees a config file
// (migrating the old system-wide one, or generating one with a fresh psk),
// then drives the first-run TCC prompt and login-item registration.
func platformBootstrap(log *slog.Logger) {
	ensureConfigDarwin(log)
	if !inAppBundle() {
		return // terminal/diagnostic run: never prompt, never register
	}
	switch hidpp.TCCState() { // 0 granted, 1 denied, 2 unknown
	case 0:
		registerLoginItem(log)
	case 2:
		log.Info("requesting Input Monitoring — 请在弹出的系统窗口点「允许」")
		if hidpp.TCCRequest() {
			log.Info("Input Monitoring granted")
			registerLoginItem(log)
		} else {
			log.Warn("Input Monitoring not granted; opening settings panel — tick mxkeysd, then reopen the app")
			openInputMonitoringPane()
		}
	case 1:
		log.Warn("Input Monitoring previously denied; opening settings panel — tick mxkeysd, then reopen the app")
		openInputMonitoringPane()
	}
}

func ensureConfigDarwin(log *slog.Logger) {
	path := platformConfigPath()
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	if _, err := os.Stat(path); err == nil {
		return
	}
	// Migrate from the previous system-wide installer location, if readable.
	if b, err := os.ReadFile("/Library/Application Support/mxkeysd/config.toml"); err == nil && len(b) > 0 {
		if err := os.WriteFile(path, b, 0o644); err == nil {
			log.Info("migrated config from previous install", "path", path)
			return
		}
	}
	psk := make([]byte, 16)
	if _, err := rand.Read(psk); err != nil {
		log.Error("cannot generate psk", "err", err)
		return
	}
	name, err := os.Hostname()
	if err != nil || name == "" {
		name = "mac"
	}
	toml := fmt.Sprintf(`# mxkeysd 配置（首次启动自动生成）
name = %q
channel = -1
trigger = "trackpad"
# 所有机器的 psk 必须一致——把这一串同步到 Windows 机器的 config.toml
psk = %q
`, name, hex.EncodeToString(psk))
	if err := os.WriteFile(path, []byte(toml), 0o644); err != nil {
		log.Error("cannot create config", "path", path, "err", err)
		return
	}
	log.Info("created default config", "path", path, "psk_note", "把 psk 同步到其它机器的 config.toml")
}
