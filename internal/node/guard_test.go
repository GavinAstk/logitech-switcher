package node

import (
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"
)

type hangKB struct {
	mu      sync.Mutex
	calls   int
	release chan struct{} // closed to let hung calls finish
}

func (h *hangKB) Present() bool {
	h.mu.Lock()
	h.calls++
	h.mu.Unlock()
	<-h.release
	return true
}

func (h *hangKB) CurrentHost() (int, bool) {
	h.mu.Lock()
	h.calls++
	h.mu.Unlock()
	<-h.release
	return 0, true
}

func (h *hangKB) Push(int) error {
	h.mu.Lock()
	h.calls++
	h.mu.Unlock()
	<-h.release
	return nil
}

// presentOKKB answers Present instantly but hangs the write path forever:
// the exact post-wedge state of a half-dead BLE link (enumeration keeps
// working; report I/O hangs). Regression for the 2026-12-05 "restart every
// few hours" — the old wedge detector reset on ANY call, so a healthy
// Present masked a permanently hung write path and self-restart never fired.
type presentOKKB struct {
	release chan struct{}
}

func (p *presentOKKB) Present() bool { return true }

func (p *presentOKKB) CurrentHost() (int, bool) { <-p.release; return 0, true }

func (p *presentOKKB) Push(int) error { <-p.release; return nil }

// A Keyboard whose calls hang forever must never block the guard's
// callers: each call returns a benign fallback within its deadline.
func TestGuardReturnsOnHungCalls(t *testing.T) {
	h := &hangKB{release: make(chan struct{})}
	t.Cleanup(func() { close(h.release) })
	g := Guarded(h, slog.New(slog.NewTextHandler(io.Discard, nil)), 50*time.Millisecond)

	done := make(chan struct{})
	go func() {
		defer close(done)
		if g.Present() {
			t.Error("hung Present must fall back to last known (false)")
		}
		if _, ok := g.CurrentHost(); ok {
			t.Error("hung CurrentHost must report not-present")
		}
		if err := g.Push(1); !errors.Is(err, errHIDTimeout) {
			t.Errorf("hung Push must return timeout error, got %v", err)
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("guard blocked on a hung keyboard")
	}
}

// healthyKB answers instantly.
type healthyKB struct{ present bool }

func (h healthyKB) Present() bool            { return h.present }
func (h healthyKB) CurrentHost() (int, bool) { return 2, true }
func (h healthyKB) Push(int) error           { return nil }

func TestGuardPassesThroughHealthyCalls(t *testing.T) {
	g := Guarded(healthyKB{present: true}, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second)
	if !g.Present() {
		t.Fatal("healthy Present must pass through")
	}
	if ch, ok := g.CurrentHost(); !ok || ch != 2 {
		t.Fatalf("healthy CurrentHost must pass through, got %d %v", ch, ok)
	}
	if err := g.Push(0); err != nil {
		t.Fatalf("healthy Push must pass through, got %v", err)
	}
	if g.(*guard).wedged() {
		t.Fatal("healthy device must never read as wedged")
	}
}

// A write path hanging forever while Present stays healthy must be judged
// wedged after the timeout budget — enumeration health must NOT mask it.
func TestGuardWritePathWedgeDespiteHealthyPresent(t *testing.T) {
	p := &presentOKKB{release: make(chan struct{})}
	t.Cleanup(func() { close(p.release) })
	g := Guarded(p, slog.New(slog.NewTextHandler(io.Discard, nil)), 20*time.Millisecond).(*guard)
	if g.wedged() {
		t.Fatal("fresh guard must not read wedged")
	}
	for range writeTimeoutBudget {
		g.CurrentHost() // each times out after 20ms
	}
	if !g.wedged() {
		t.Fatal("sustained write-path timeouts must read wedged even with a healthy Present")
	}
	// One write-path success clears the verdict (link recovered).
	g.mu.Lock()
	g.consecTO = 0
	g.mu.Unlock()
	if g.wedged() {
		t.Fatal("cleared timeout streak must un-wedge")
	}
}

// Stale write bursts (keyboard left, no fresh attempts) must not hold a
// process wedged: recency gates the verdict.
func TestGuardStaleWedgeExpires(t *testing.T) {
	p := &presentOKKB{release: make(chan struct{})}
	t.Cleanup(func() { close(p.release) })
	g := Guarded(p, slog.New(slog.NewTextHandler(io.Discard, nil)), 10*time.Millisecond).(*guard)
	for range writeTimeoutBudget {
		g.CurrentHost()
	}
	g.mu.Lock()
	g.lastWrite = time.Now().Add(-2 * writeWedgeRecency)
	g.mu.Unlock()
	if g.wedged() {
		t.Fatal("old write-attempt burst with no fresh attempts must not stay wedged")
	}
}
