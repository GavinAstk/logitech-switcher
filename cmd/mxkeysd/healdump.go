package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
)

// healPath: a second, dead-simple evidence channel that never goes through
// slog or logPipe — those are exactly the components suspected of dying.
// The 2026-12-07 freezes on win proved the failure is invisible from the
// normal log AND survived the rollover logic: hours of silence from a
// process still answering TCP. To autopsy such a freeze the evidence has
// to live somewhere the wedge cannot reach.
func healPath() string {
	return filepath.Join(filepath.Dir(defaultLogPath()), "mxkeysd-heal.log")
}

// healBeats counts direct-file heartbeat appends (diagnostics: if the main
// log freezes while this file stays fresh, the wedge is the log pipeline,
// not the process).
var healBeats atomic.Int64

// healBeat appends a one-line liveness stamp directly to the side file:
// no slog, no logPipe, bounded at 2s. This is the witness that distinguishes
// "log pipeline died" from "goroutines died" in a diag AFTER the fact —
// exactly the ambiguity that made the 2026-12-07 07:10 win freeze (log
// silent 7.9h, TCP answering, self-restart silent too) undiagnosable.
func healBeat(what string) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		f, err := os.OpenFile(healPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return
		}
		defer f.Close()
		fmt.Fprintf(f, "%s %s\n", time.Now().Format(time.RFC3339), what)
	}()
	select {
	case <-done:
		healBeats.Add(1)
	case <-time.After(2 * time.Second):
	}
}

// keyGoroutines: stack blocks worth reading first when presence dies —
// the victim loop, the self-restart watchdog itself, and the give/push
// paths. diag only tails the heal file, so these blocks go FIRST in the
// dump: the tail is what arrives, and it names where presence froze.
// "commonHandler" catches EVERY victim of the wedged slog handler mutex,
// whoever they are — that list is the fingerprint of a log-path deadlock.
var keyGoroutines = []string{"presenceWatch", "handleGive", "pushRetried", "commonHandler"}

// healDump appends one reason line, a KEY-BLOCKS section (stack blocks
// matching keyGoroutines), then the FULL goroutine dump — all written
// directly, no slog, no logPipe. Bounded at 5s so it can never delay the
// restart it precedes: a dump that itself hangs is a finding too (the side
// file then simply lacks the entry).
func healDump(reason string) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		dump := string(buf[:n])
		f, err := os.OpenFile(healPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return
		}
		defer f.Close()
		// KEY BLOCKS FIRST: diag tails the heal file, so what it always
		// sees must be the answer, not the 60KB of irrelevant waits that
		// follows. (First cut used strings.Split(dump, "\n\ngoroutine ")
		// and then tested HasPrefix "goroutine " — the separator eats the
		// prefix, so no block ever matched and the section was empty.)
		fmt.Fprintf(f, "=== %s %s\n--- key blocks\n", time.Now().Format(time.RFC3339), reason)
		for _, block := range strings.Split(dump, "\n\n") {
			for _, pat := range keyGoroutines {
				if strings.Contains(block, pat) {
					fmt.Fprintf(f, "%s\n\n", block)
					break
				}
			}
		}
		fmt.Fprintf(f, "--- full dump\n%s\n", dump)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
}
