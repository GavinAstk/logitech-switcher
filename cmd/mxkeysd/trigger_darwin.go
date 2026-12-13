package main

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/GavinAstk/logitech-switcher/internal/config"
	"github.com/GavinAstk/logitech-switcher/internal/node"
	"github.com/GavinAstk/logitech-switcher/internal/trackpad"
)

var (
	errMouseUnsupported = errors.New("mouse trigger requires Windows raw input; use trigger = \"trackpad\" on macOS")
	errUnknownTrigger   = errors.New("unknown trigger")
)

func platformConfigPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Application Support", "mxkeysd", "config.toml")
}

func platformLogPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Application Support", "mxkeysd", "mxkeysd.log")
}

// startTrigger wires the configured trigger source into the node.
func startTrigger(cfg *config.Config, n *node.Node, _ *slog.Logger) error {
	switch cfg.Trigger {
	case config.TriggerTrackpad:
		trackpad.OnTouch = func() { n.TriggerSample(time.Now()) }
		if err := trackpad.Start(); err != nil {
			return err
		}
		// Runtime proof the trigger is alive: if no callback frames have
		// arrived 20s in, the pipeline is dead (TCC or an OS change) —
		// surface it instead of silently never switching.
		go func() {
			time.Sleep(20 * time.Second)
			if f, _ := trackpad.Stats(); f == 0 {
				slog.Warn("trackpad silent after 20s: touch it once, then check Input Monitoring for this binary")
			}
		}()
		return nil
	case config.TriggerMouse, config.TriggerG102:
		return errMouseUnsupported
	default:
		return errUnknownTrigger
	}
}
