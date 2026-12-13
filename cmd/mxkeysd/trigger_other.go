//go:build !darwin && !windows

package main

import (
	"errors"
	"log/slog"

	"github.com/GavinAstk/logitech-switcher/internal/config"
	"github.com/GavinAstk/logitech-switcher/internal/node"
)

var (
	errG102Unsupported = errors.New("g102 trigger not available on this platform")
	errUnknownTrigger  = errors.New("unknown trigger")
)

func platformConfigPath() string { return "config.toml" }
func platformLogPath() string    { return "mxkeysd.log" }

func startTrigger(cfg *config.Config, n *node.Node, _ *slog.Logger) error {
	return errors.New("no trigger adapters implemented for this GOOS")
}
