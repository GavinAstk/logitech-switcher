package main

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/GavinAstk/logitech-switcher/internal/config"
	"github.com/GavinAstk/logitech-switcher/internal/node"
	"github.com/GavinAstk/logitech-switcher/internal/rawin"
)

var (
	errUnknownTrigger = errors.New("unknown trigger")
)

func platformConfigPath() string {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		return "config.toml"
	}
	return filepath.Join(base, "mxkeysd", "config.toml")
}

func platformLogPath() string {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		return "mxkeysd.log"
	}
	return filepath.Join(base, "mxkeysd", "mxkeysd.log")
}

func startTrigger(cfg *config.Config, n *node.Node, log *slog.Logger) error {
	switch cfg.Trigger {
	case config.TriggerMouse, config.TriggerG102:
		// Any-mouse: raw input delivers samples for every registered
		// mouse; no device identity needed, swapping mice needs no config.
		return rawin.Start(log, func() {
			n.TriggerSample(time.Now())
		})
	case config.TriggerTrackpad:
		return errors.New("trackpad trigger not implemented on windows")
	default:
		return errUnknownTrigger
	}
}
