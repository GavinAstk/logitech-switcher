// Command mxkeysd is the per-host daemon: it watches the configured trigger
// device, arbitrates keyboard ownership over the LAN and pushes the MX Keys
// to its own Easy-Switch channel when the user shows intent.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"strconv"
	"syscall"
	"time"

	"fyne.io/systray"

	"github.com/GavinAstk/logitech-switcher/internal/config"
	"github.com/GavinAstk/logitech-switcher/internal/hidpp"
	"github.com/GavinAstk/logitech-switcher/internal/lan"
	"github.com/GavinAstk/logitech-switcher/internal/node"
)

// buildStamp is injected via -ldflags -X at release time so a diag can prove
// which binary actually runs on a machine (served file vs installed process).
var buildStamp = "dev"

func main() {
	defer func() {
		if r := recover(); r != nil {
			// A GUI-subsystem build has no console and the runtime writes
			// panics to the raw fd 2, bypassing the os.Stderr redirect —
			// without this, a crash leaves no trace at all.
			f, err := os.OpenFile(defaultLogPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
			if err == nil {
				fmt.Fprintf(f, "panic(build %s): %v\n%s\n", buildStamp, r, debug.Stack())
				f.Close()
			}
			os.Exit(2)
		}
	}()
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "mxkeysd:", err)
		os.Exit(1)
	}
}

// defaultConfigPath is platform-specific (platformConfigPath in
// trigger_<os>.go); MXKEYSD_CONFIG overrides it.
func defaultConfigPath() string {
	if p := os.Getenv("MXKEYSD_CONFIG"); p != "" {
		return p
	}
	return platformConfigPath()
}

func defaultLogPath() string { return platformLogPath() }

func run(args []string) error {
	fs := flag.NewFlagSet("mxkeysd", flag.ContinueOnError)
	cfgPath := fs.String("config", defaultConfigPath(), "config file path")
	pushN := fs.Int("push", -1, "diagnostic: push keyboard to this 0-based channel and exit")
	probe := fs.Bool("probe", false, "probe the keyboard device and exit")
	grant := fs.Bool("grant", false, "prompt for Input Monitoring (macOS) and exit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	lvl := slog.LevelInfo
	if os.Getenv("MXKEYSD_DEBUG") != "" {
		lvl = slog.LevelDebug
	}
	// The redirect helpers are no-ops on a real terminal, so this is safe
	// unconditionally: diagnostics run via `open --args` (no TTY) land their
	// answer in the log file instead of a dead handle.
	redirectStdioToFile(defaultLogPath())
	// AFTER the redirect: the slog handler binds its writer at creation
	// time; building it first pins a GUI build to the dead stderr handle
	// and the log file stays empty forever.
	// Redirected stdio goes through logPipe: one wedged append used to
	// freeze every goroutine that logged behind the handler mutex (9-hour
	// not-holding deadlock, 2026-12-05). A terminal keeps direct output.
	var logW io.Writer = os.Stderr
	if !stdioIsTerminal() {
		logW = newLogPipe(defaultLogPath())
	}
	// pipeHandler, NOT NewTextHandler: identical output format, no mutex
	// (see pipehandler.go — three wins freezes proved the handler lock is
	// a kill point whose holder is invisible in every dump).
	log := slog.New(newPipeHandler(logW, lvl))
	if !*probe && !*grant {
		platformBootstrap(log)
	}
	log.Info("input-monitoring tcc state", "state", hidpp.TCCState()) // 0 granted, 1 denied, 2 unknown

	if *grant {
		// macOS attributes the request to the RESPONSIBLE process: run from
		// a terminal, the prompt (and any grant) lands on the terminal app,
		// never on this binary. A launchd daemon has no responsible process
		// and can never prompt at all — it is only ever authorized by adding
		// its path manually in Input Monitoring. So this subcommand is a
		// diagnostic, not an install path.
		if hidpp.TCCRequest() {
			fmt.Println("Input Monitoring: granted for the current responsible process (see -probe)")
			return nil
		}
		return fmt.Errorf("Input Monitoring not granted for this process context (state=%d).\n"+
			"Prompts from a terminal are attributed to the terminal app (e.g. iTerm), not\n"+
			"to this binary. To grant the launchd daemon: System Settings → Input\n"+
			"Monitoring → '+' → paste this binary's full path, then kickstart.", hidpp.TCCState())
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("config not found at %s (copy config.example.toml)", *cfgPath)
		}
		return err
	}

	if *probe {
		return probeDevice(cfg)
	}
	if *pushN >= 0 {
		return pushDevice(cfg, *pushN)
	}

	kb := node.Guarded(hidpp.NewDevice(cfg.DeviceName), log, 10*time.Second)
	n, err := node.New(log, cfg, kb, node.DefaultVars())
	if err != nil {
		return err
	}

	// Start the trigger FIRST: on macOS, registering MultitouchSupport must
	// happen before any IOHIDManager open (node.Start reads CurrentHost),
	// and edges arriving before Start are harmless (arbitrated away until
	// the channel is known).
	if err := startTrigger(cfg, n, log); err != nil {
		// Without a trigger the node still fully participates on the LAN:
		// it answers peers' give requests and adopts manual arrivals. Not
		// fatal — log loudly and keep serving.
		log.Warn("trigger unavailable, running observe-only", "trigger", cfg.Trigger, "err", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	n.Start(ctx)

	// Self-heal watchdog: if the device layer times out on EVERY call for
	// minutes (the guard leaked them all into a wedged kernel link), a
	// fresh process is the only reliable recovery — do it ourselves
	// instead of waiting for the user (2026-12-05: hours of manual
	// restarts). Bounded: after the restart budget the wedge only logs.
	go func() {
		var lastDump time.Time
		for i := 0; ; i++ {
			time.Sleep(30 * time.Second)
			// Independent witness BEFORE any shared state: heal.log (direct
			// file, no slog/logPipe) proves this goroutine was alive
			// through any freeze. Stale main log + fresh heal lines = the
			// log pipeline died; fresh beats STOPPING = this goroutine
			// died, and the last beat timestamp pins the moment.
			if i%2 == 0 {
				healBeat(fmt.Sprintf("watchdog alive beats=%d", healBeats.Load()))
			}
			hbStale := n.HeartbeatStale(node.HeartbeatStaleAfter)
			if !hbStale && !n.Wedged() {
				continue
			}
			// From here on: NEVER touch slog. The wedge we recover from IS
			// often a dead slog handler mutex (2026-12-07 22:27 win: the
			// watchdog detected the stale heartbeat, wrote its healDump,
			// then froze forever on the very next log.Error — a zombie
			// that kept ACKing gives for another 22 minutes while every
			// push died behind the same mutex). Evidence goes to heal.log.
			gen := restartGen()
			if time.Since(lastDump) > 10*time.Minute {
				lastDump = time.Now()
				healDump(fmt.Sprintf("self-restart heartbeat_stale=%v gen=%d", hbStale, gen))
			}
			// Budget exhausted: EXIT, do not zombie-continue. 2026-12-08
			// morning: gen=5 sat in "budget exhausted" for an hour while
			// ACKing every give and pushing nothing — the user hammered
			// the trigger seeing nothing. The keepalive task relaunches
			// within 60s from a clean task environment (gen resets to 0),
			// so the budget renews; a dead-radio loop is paced to ~1
			// restart per wedge-detection window (≥6min), never a storm.
			if gen >= restartBudget {
				healBeat(fmt.Sprintf("restart budget exhausted gen=%d; exiting for keepalive", gen))
				os.Exit(1)
			}
			err := restartProcess(gen + 1)
			healBeat(fmt.Sprintf("self-restart attempted gen=%d err=%v", gen, err))
			if err != nil {
				os.Exit(1) // keepalive task relaunches within a minute
			}
			os.Exit(0)
		}
	}()

	tcpAddr := n.Addr()
	_, tcpPortStr, _ := net.SplitHostPort(tcpAddr)
	tcpPort, _ := strconv.Atoi(tcpPortStr)

	// Multicast hellos carry name/channel/prio; every fresh peer gets an
	// authenticated TCP command connection.
	var disc *lan.Discovery
	if cfg.Multicast != "" {
		disc, err = lan.NewDiscovery(log, []byte(cfg.PSK), cfg.Name,
			cfg.TriggerPrio, n.Channel(), cfg.UDPPort, tcpPort, cfg.Multicast)
		if err != nil {
			log.Warn("multicast discovery disabled", "err", err)
		} else {
			disc.Start(func(addr, name string) { n.ConnectPeer(addr, name) })
			defer disc.Close()
		}
	}
	for _, p := range cfg.Peers {
		if disc != nil {
			disc.StaticPeer(p.Host, p.Port, n.ConnectPeer)
		} else {
			n.ConnectPeer(net.JoinHostPort(p.Host, strconv.Itoa(p.Port)), p.Host)
		}
	}

	// Keep the announced channel fresh: autodetect until the keyboard lands
	// here once, then republish in case of manual Easy-Switch changes.
	go func() {
		for ctx.Err() == nil {
			if c := n.Channel(); c < 0 {
				if h, ok := kb.CurrentHost(); ok {
					n.SetChannel(h)
					log.Info("channel autodetected", "channel", h)
					if disc != nil {
						disc.SetChan(h)
					}
				} else {
					log.Debug("channel probe failed", "err", hidpp.LastErr())
				}
			} else if disc != nil {
				disc.SetChan(c)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
		}
	}()

	log.Info("mxkeysd running", "name", cfg.Name, "trigger", cfg.Trigger,
		"channel", n.Channel(), "tcp", tcpAddr, "static_peers", len(cfg.Peers))
	log.Info("build", "stamp", buildStamp)

	if shouldRunTray() {
		// systray owns the main thread (NSApplication / Win32 message pump)
		// and only unblocks on systray.Quit(). The Quit menu item calls it
		// directly; a SIGTERM (launchd stop, `kill`) cancels ctx instead, so
		// mirror that into the tray loop or signals would hang forever.
		go func() {
			<-ctx.Done()
			systray.Quit()
		}()
		runtime.LockOSThread()
		systray.Run(func() { buildTray(n, log, ctx) }, func() {})
	} else {
		<-ctx.Done()
	}
	log.Info("shutting down")
	done := make(chan struct{})
	go func() { n.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		// n.Stop hangs on a wedged goroutine (or systray's unwind stalled
		// upstream on Windows): lingering zombies kept :5358 hostage and
		// silently broke switching for the next instance. Never linger.
		log.Error("shutdown timed out; forcing exit")
		os.Exit(1)
	}
	return nil
}

func probeDevice(cfg *config.Config) error {
	state := hidpp.TCCState()
	fmt.Println("input-monitoring TCC state:", state, "(0 granted, 1 denied, 2 unknown)")
	if state != 0 {
		// Opening the HID manager while state is unknown implicitly prompts,
		// and a terminal run charges the prompt to the terminal app (TCC
		// responsible-process attribution). Diagnostics must never prompt.
		fmt.Println("device info withheld: not authorized for this process context")
		return nil
	}
	d := hidpp.NewDevice(cfg.DeviceName)
	fmt.Println("device present:", d.Present())
	fmt.Println("matched name:  ", hidpp.LastDetectedName())
	if h, ok := d.CurrentHost(); ok {
		fmt.Printf("this host holds it on channel %d (0-based)\n", h)
	} else {
		fmt.Println("current host:  ", hidpp.LastErr())
	}
	return nil
}

// pushDevice is the minimal end-to-end diagnostic: enumerate, resolve
// ChangeHost, send SetCurrentHost(target), then verify where the keyboard
// actually landed. Run it from the holder side (the host the keyboard is on).
func pushDevice(cfg *config.Config, target int) error {
	if target < 0 || target > 2 {
		return fmt.Errorf("channel must be 0..2 (F1..F3)")
	}
	if hidpp.TCCState() != 0 {
		return fmt.Errorf("input monitoring not granted for this process context (state=%d); launch via: open /Applications/mxkeysd.app --args -push %d", hidpp.TCCState(), target)
	}
	d := hidpp.NewDevice(cfg.DeviceName)
	if !d.Present() {
		return fmt.Errorf("device not present: %s", hidpp.LastErr())
	}
	h, ok := d.CurrentHost()
	if !ok {
		return fmt.Errorf("current host query failed: %s", hidpp.LastErr())
	}
	fmt.Printf("before: current host = %d\n", h)
	if err := d.Push(target); err != nil {
		return fmt.Errorf("push to %d failed: %w", target, err)
	}
	fmt.Printf("push to %d accepted by device\n", target)
	// The device leaves this host's bus right after ChangeHost; a success
	// here with no reply is expected (mirrors node.Push semantics).
	time.Sleep(2 * time.Second)
	if h2, ok := d.CurrentHost(); ok {
		fmt.Printf("after:  current host = %d\n", h2)
	} else {
		fmt.Printf("after:  no longer enumerable here (%s) = consistent with a successful switch\n", hidpp.LastErr())
	}
	return nil
}
