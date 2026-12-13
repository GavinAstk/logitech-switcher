package main

// Status-bar tray shared by macOS (.app runs) and Windows (always). The menu
// is a live view of the node: channel, keyboard presence, peers — plus
// login-item toggle and, on macOS, re-triggering the Input Monitoring grant.
// systray callbacks arrive on their own goroutines; everything touched here
// is either atomic-by-construction (systray item setters) or mutex-guarded
// inside node.Node.Status().

import (
	"context"
	_ "embed"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"

	"fyne.io/systray"

	"github.com/GavinAstk/logitech-switcher/internal/node"
)

//go:embed assets/tray.png
var trayTemplatePNG []byte

//go:embed assets/mxkeysd.ico
var trayIconICO []byte

// trayUI holds the live menu items refreshed by the ticker.
type trayUI struct {
	n       *node.Node
	log     *slog.Logger
	head    *systray.MenuItem
	peerSub *systray.MenuItem
	roster  string
	auto    *systray.MenuItem
	grant   *systray.MenuItem
}

func buildTray(n *node.Node, log *slog.Logger, ctx context.Context) {
	t := &trayUI{n: n, log: log}

	systray.SetTemplateIcon(trayTemplatePNG, trayIconICO)
	t.head = systray.AddMenuItem("mxkeysd starting…", "mxkeysd")
	t.head.Disable()
	systray.AddSeparator()
	t.peerSub = systray.AddMenuItem("Peers", "connected peers")
	systray.AddSeparator()
	if loginSupported() {
		t.auto = systray.AddMenuItemCheckbox("Launch at login",
			"start mxkeysd automatically when you sign in", loginStatus() == 1)
	}
	if grantVisible() {
		t.grant = systray.AddMenuItem("Request Input Monitoring…",
			"show the macOS permission prompt again")
	}
	logItem := systray.AddMenuItem("Open log", defaultLogPath())
	systray.AddSeparator()
	quit := systray.AddMenuItem("Quit mxkeysd", "")

	if t.auto != nil {
		go func() {
			for range t.auto.ClickedCh {
				on := !t.auto.Checked()
				if err := loginSet(on); err != nil {
					t.log.Warn("login item toggle failed", "on", on, "err", err)
					continue
				}
				if on {
					t.auto.Check()
				} else {
					t.auto.Uncheck()
				}
				t.log.Info("login item toggled", "enabled", on)
			}
		}()
	}
	if t.grant != nil {
		go func() {
			for range t.grant.ClickedCh {
				go func() { // prompt blocks until the user answers
					t.log.Info("Input Monitoring requested from tray", "granted", grantNow())
				}()
			}
		}()
	}
	go func() {
		for range logItem.ClickedCh {
			openLog(defaultLogPath())
		}
	}()
	go func() {
		for range quit.ClickedCh {
			// systray's own unwind has stalled on Windows before (icon
			// vanished, process lingered for days holding :5358 and
			// breaking the next launch — observed 11-27). Arm a fuse: if
			// teardown does not finish promptly, force the process out.
			go func() {
				time.Sleep(5 * time.Second)
				t.log.Error("shutdown stalled after tray quit; forcing exit")
				os.Exit(1)
			}()
			systray.Quit()
		}
	}()

	go t.refresh(ctx)
}

func (t *trayUI) refresh(ctx context.Context) {
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		t.update(t.n.Status())
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (t *trayUI) update(s node.NodeStatus) {
	ch := "unknown"
	if s.Channel >= 0 {
		ch = fmt.Sprintf("F%d", s.Channel+1)
	}
	kb := "on another device"
	if s.KBHere {
		kb = "here"
	}
	head := fmt.Sprintf("%s · channel %s · keyboard %s", s.Name, ch, kb)
	t.head.SetTitle(head)
	t.head.SetTooltip(head)
	// Peers render as ONE title-updated line. Creating/removing menu
	// items was a steady source of ghosts: fyne systray's Remove() can
	// silently no-op on Windows while the shell holds the menu open, so
	// every roster rebuild leaked duplicate "● mac" rows (observed: 5
	// identical rows although the peer map holds exactly one entry).
	// SetTitle-only updates cannot leak anything.
	up := 0
	names := make([]string, 0, len(s.Peers))
	seen := map[string]bool{}
	for _, p := range s.Peers {
		key := p.Name
		if key == "" {
			key = p.Addr
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		if p.Connected {
			up++
			names = append(names, "● "+key)
		} else {
			names = append(names, "○ "+key)
		}
	}
	sort.Strings(names)
	roster := fmt.Sprintf("Peers (%d/%d online): %s", up, len(names), strings.Join(names, "  "))
	if len(names) == 0 {
		roster = "Peers (none configured)"
	}
	if roster != t.roster {
		t.roster = roster
		t.peerSub.SetTitle(roster)
		t.log.Info("tray peers updated", "rows", len(names), "names", names)
	}
}
