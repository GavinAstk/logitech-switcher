//go:build !darwin && !windows

package main

import "log/slog"

func platformBootstrap(log *slog.Logger) {}
func redirectStdioToFile(path string)    {}

func stdioIsTerminal() bool { return false }
