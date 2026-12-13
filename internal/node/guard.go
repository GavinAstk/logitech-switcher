package node

import (
	"errors"
	"log/slog"
	"sync"
	"time"
)

// guard wraps a Keyboard with hard per-call deadlines. The platform HID
// implementations make synchronous calls (Windows: HidD_SetOutputReport /
// WriteFile on a fresh handle; macOS: synchronous IOKit report calls) that
// can hang FOREVER on a half-dead BLE link — the kernel offers no timeout
// for them. When that happens on a bare Keyboard the calling goroutine
// freezes with it: the 2026-12-05 18:13 incident was presenceWatch dying in
// a keep-warm CurrentHost right after the keyboard arrived, which froze
// kbHere, swallowed every later push into the same hang, and left the
// keyboard unmovable until the user restarted the daemon — the "needs a
// restart every few hours" symptom.
//
// A guarded call runs the real operation in a helper goroutine and returns
// a benign fallback after the timeout. The hung goroutine (and its device
// handle) is leaked on purpose — the daemon must keep serving while the
// kernel sorts the link out; a leak only happens while hardware is
// genuinely wedged, and wedge warnings rate-limit the log.
//
// Wedge detection is on the WRITE path ONLY (CurrentHost / Push), never
// Present: Present is pure enumeration (open access-0 + close, it never
// touches the working handle) and keeps answering instantly even while the
// write path hangs forever. A first cut that reset its timer on ANY call
// therefore never fired the self-restart while the keyboard sat stuck on a
// wedged host — exactly the "still need to restart by hand every so often"
// that remained after the guard shipped.
type guard struct {
	kb  Keyboard
	to  time.Duration
	log *slog.Logger

	mu          sync.Mutex
	lastPresent bool
	lastWarn    map[string]time.Time

	// Write-path health. consecTO counts back-to-back write-path timeouts
	// (CurrentHost/Push); any write-path success resets it to 0. lastWrite
	// is when a write path was last ATTEMPTED — a wedge only counts while
	// attempts keep arriving (keep-warm hammers CurrentHost every poll
	// while we hold the keyboard), so a stale burst after the keyboard has
	// moved on does not hold the process wedged.
	consecTO  int
	lastWrite time.Time
}

// writeTimeoutBudget: this many consecutive write-path timeouts in a row
// (no success between) is treated as a hard wedge. Keep-warm + pushRetried
// attempt the write path ~once per second, so this is a handful of seconds
// of total failure — short enough to recover fast, long enough to ride out
// one or two transient BLE dropouts.
const writeTimeoutBudget = 5

// writeWedgeRecency: a write-path wedge is only believed while a write was
// attempted this recently; older bursts are ignored (the keyboard left).
const writeWedgeRecency = 60 * time.Second

// Guarded wraps kb so every call returns within to.
func Guarded(kb Keyboard, log *slog.Logger, to time.Duration) Keyboard {
	if to <= 0 {
		to = 10 * time.Second
	}
	return &guard{kb: kb, to: to, log: log, lastWarn: map[string]time.Time{}}
}

// wedged reports whether the write path is hard-wedged: more than
// writeTimeoutBudget consecutive write-path timeouts, with the last attempt
// fresh enough that the link is still in use. Present health is irrelevant.
func (g *guard) wedged() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.consecTO >= writeTimeoutBudget && time.Since(g.lastWrite) <= writeWedgeRecency
}

func (g *guard) writeAttempt() {
	g.mu.Lock()
	g.lastWrite = time.Now()
	g.mu.Unlock()
}

func (g *guard) writeOK() {
	g.mu.Lock()
	g.consecTO = 0
	g.mu.Unlock()
}

func (g *guard) writeTimeout() {
	g.mu.Lock()
	g.consecTO++
	g.mu.Unlock()
}

// warn logs at most one wedge line per operation per 30s.
func (g *guard) warn(op string, note string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if t, ok := g.lastWarn[op]; ok && time.Since(t) < 30*time.Second {
		return
	}
	g.lastWarn[op] = time.Now()
	g.log.Warn("HID call hung; timed out", "op", op, "after", g.to.String(), "note", note)
}

func (g *guard) Present() bool {
	res := make(chan bool, 1)
	go func() { res <- g.kb.Present() }()
	select {
	case v := <-res:
		g.mu.Lock()
		g.lastPresent = v
		g.mu.Unlock()
		return v
	case <-time.After(g.to):
		g.warn("present", "returning last known presence; presence never flaps on a hung call")
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.lastPresent
	}
}

func (g *guard) CurrentHost() (int, bool) {
	type r struct {
		h  int
		ok bool
	}
	g.writeAttempt()
	res := make(chan r, 1)
	go func() {
		h, ok := g.kb.CurrentHost()
		res <- r{h, ok}
	}()
	select {
	case v := <-res:
		g.writeOK()
		return v.h, v.ok
	case <-time.After(g.to):
		g.writeTimeout()
		g.warn("current_host", "treated as not-present; keep-warm skipped this tick")
		return 0, false
	}
}

func (g *guard) Push(target int) error {
	g.writeAttempt()
	res := make(chan error, 1)
	go func() { res <- g.kb.Push(target) }()
	select {
	case err := <-res:
		g.writeOK()
		return err
	case <-time.After(g.to):
		g.writeTimeout()
		g.warn("push", "push may still land late on the wedged link; holder will retry")
		return errHIDTimeout
	}
}

var errHIDTimeout = errors.New("HID push timed out (device link hung)")
