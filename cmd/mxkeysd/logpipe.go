package main

import (
	"fmt"
	"os"
	"sync/atomic"
	"time"
)

// logPipe decouples logging from the log file's health. One wedged write to
// mxkeysd.log (Defender scan, sync client, backup agent — %LOCALAPPDATA%
// and ~/Library are prime targets) used to be terminal for the whole
// process: the slog handler serialises writers on an internal mutex, so a
// single blocked Write froze every goroutine that logged — including the
// presence watcher (kbHere stuck at a stale false → cluster-wide
// "not-holding" deadlock: 2026-12-05, win served rejects from a fully
// frozen process for 9 hours) and handleGive (reject written, handler
// leaked before its push).
//
// Write copies the record into a bounded queue and returns immediately;
// one flusher goroutine owns the file. If a file write stalls past
// stallLimit the flusher abandons that handle (closing a wedged handle can
// itself block) and reopens. If a whole PATH stays wedged — fresh handles
// keep hitting the same locked inode — the flusher abandons the path for
// good and rolls to a numbered side file, so a live process always has a
// live log: observability must not die with one file (2026-12-06/07: two
// ~1h blind windows exactly like this, process healthy, TCP answering,
// log-age useless). Records that arrive while the queue is full are dropped
// and the drop count surfaces in the log the moment the stream flows again.
type logPipe struct {
	in      chan []byte
	dropped atomic.Int64
}

const (
	logQueueSize = 8192
	stallLimit   = 5 * time.Second
	// failLimit: consecutive write/open failures on one path before that
	// path is abandoned. A fresh handle wedging the same way proves the
	// file (not the handle) is locked; retrying it is stalling forever.
	failLimit = 3
	// logPathSlots: mxkeysd.log and mxkeysd.log.1, cycling back to the
	// original after a full cycle — scanner locks usually lift within
	// minutes, and the cycle doubles as the retry interval.
	logPathSlots = 2
)

func newLogPipe(path string) *logPipe {
	p := &logPipe{in: make(chan []byte, logQueueSize)}
	go p.flush(path)
	return p
}

func (p *logPipe) Write(b []byte) (int, error) {
	cp := make([]byte, len(b))
	copy(cp, b) // slog reuses its buffer
	select {
	case p.in <- cp:
	default:
		p.dropped.Add(1)
	}
	return len(b), nil
}

// pathAt: slot 0 = path; slot n>0 = path.n (the rollover side files).
func pathAt(path string, slot int) string {
	if slot == 0 {
		return path
	}
	return fmt.Sprintf("%s.%d", path, slot)
}

// flush owns the log file(s) forever. A stalled write abandons the handle
// and reopens the same path; failLimit consecutive failures on a path
// (writes or open stalls — both prove the file itself is locked) abandon
// the PATH and roll to the next numbered side file. The flusher must never
// stop: while it lives at least one destination is live and diag's log-age
// stays truthful.
func (p *logPipe) flush(path string) {
	slot := 0
	fails := 0
	f := openStallGuarded(pathAt(path, slot))
	notify := func(msg string) {
		if f != nil {
			writeStallGuarded(f, []byte("logpipe: "+msg+"\n"))
		}
	}
	for b := range p.in {
		if !writeStallGuarded(f, b) {
			// The write wedged (or no handle is held): reopen WITH a guard.
			// An unguarded os.OpenFile on a file a scanner has locked can
			// itself block forever — that killed the flusher at
			// 2026-12-05 21:11 while the daemon stayed healthy, freezing
			// the log for hours and making a live process look dead.
			fails++
			f = openStallGuarded(pathAt(path, slot))
			if f != nil && fails < failLimit {
				notify("log file stalled >" + stallLimit.String() + "; handle reopened")
			}
		} else {
			fails = 0
		}
		if fails >= failLimit {
			prev := pathAt(path, slot)
			slot = (slot + 1) % logPathSlots
			fails = 0
			f = openStallGuarded(pathAt(path, slot))
			notify(fmt.Sprintf("%s wedged (%d consecutive failures); log rolled to %s",
				prev, failLimit, pathAt(path, slot)))
		}
		if d := p.dropped.Swap(0); d > 0 {
			notify(fmt.Sprintf("dropped %d log lines while the log was stalled", d))
		}
	}
}

func openStallGuarded(path string) *os.File {
	res := make(chan *os.File, 1)
	go func() { res <- openLogFile(path) }()
	select {
	case f := <-res:
		return f
	case <-time.After(stallLimit):
		return nil
	}
}

func openLogFile(path string) *os.File {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil
	}
	return f
}

// writeStallGuarded writes on a helper goroutine and gives up after
// stallLimit. A timed-out write (and its goroutine) is leaked on purpose:
// that is the whole point — the daemon outlives a wedged file handle.
// An IMMEDIATE error counts as a failure too: an AV sharing violation,
// ENOSPC or a dead handle returns instantly with err != nil — the first
// cut discarded that error and reported success, so the 2026-12-07 07:10
// win freeze (7.9h of silently dropped lines, process and presence fully
// healthy, no rollover, no self-restart — nothing wrong to observe except
// the log itself going dark) was undetectable and unrecoverable. Errors
// now feed the same fail counter as stalls and trigger the path rollover.
func writeStallGuarded(f *os.File, b []byte) bool {
	if f == nil {
		return false
	}
	done := make(chan error, 1)
	go func() {
		_, err := f.Write(b)
		done <- err
	}()
	select {
	case err := <-done:
		return err == nil
	case <-time.After(stallLimit):
		return false
	}
}
