//go:build windows

package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
)

// redirectStdioToFile: a -H windowsgui exe has no console — stderr is a
// dead handle. When no console is attached (double-click / scheduled task),
// point stdout/stderr at the log file before the logger is created. The
// console build run from a terminal keeps output there.

// stdioIsTerminal reports whether stdout is a real terminal (see main.go:
// only redirected stdio is routed through logPipe).
func stdioIsTerminal() bool {
	h, err := syscall.GetStdHandle(syscall.STD_OUTPUT_HANDLE)
	if err != nil || h == 0 {
		return false
	}
	var mode uint32
	return syscall.GetConsoleMode(h, &mode) == nil
}
func redirectStdioToFile(path string) {
	h, err := syscall.GetStdHandle(syscall.STD_ERROR_HANDLE)
	if err == nil && h != 0 {
		var mode uint32
		if syscall.GetConsoleMode(h, &mode) == nil {
			return // real console attached: keep stderr
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	os.Stdout = f
	os.Stderr = f
}

// platformBootstrap guarantees a config (fresh psk on first run) — the
// double-click-one-exe story depends on it: no installer, no manual edit
// before the first launch works.
func platformBootstrap(log *slog.Logger) {
	path := platformConfigPath()
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	if _, err := os.Stat(path); err == nil {
		return
	}
	psk := make([]byte, 16)
	if _, err := rand.Read(psk); err != nil {
		log.Error("cannot generate psk", "err", err)
		return
	}
	name, err := os.Hostname()
	if err != nil || name == "" {
		name = "win"
	}
	toml := fmt.Sprintf(`# mxkeysd 配置（首次启动自动生成）
name = %q
channel = -1
trigger = "mouse"
# 所有机器的 psk 必须一致——把这一串同步到 Mac 的 config.toml
psk = %q
`, name, hex.EncodeToString(psk))
	if err := os.WriteFile(path, []byte(toml), 0o644); err != nil {
		log.Error("cannot create config", "path", path, "err", err)
		return
	}
	log.Info("created default config", "path", path, "psk_note", "把 psk 同步到其它机器的 config.toml")
}
