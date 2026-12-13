package node

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/GavinAstk/logitech-switcher/internal/arbitrate"
	"github.com/GavinAstk/logitech-switcher/internal/config"
	"github.com/GavinAstk/logitech-switcher/internal/lan"
)

// fakeKB models the MX Keys as a token sitting on one channel. Push moves it
// exactly like HID++ setCurrentHost: only the holder can move it, and the
// move is what the other side's presence poll then observes.
type shared struct {
	mu sync.Mutex
	at int // channel holding the keyboard, -1 = nowhere
}

type fakeKB struct {
	s  *shared
	ch int
	mu sync.Mutex
	cw int // CurrentHost calls: evidence the keep-warm poll really ran
}

func (f *fakeKB) Present() bool {
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	return f.s.at == f.ch
}

func (f *fakeKB) CurrentHost() (int, bool) {
	f.mu.Lock()
	f.cw++
	f.mu.Unlock()
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	return f.s.at, f.s.at == f.ch
}
func (f *fakeKB) cwCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cw
}

func (f *fakeKB) Push(target int) error {
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	if f.s.at != f.ch {
		return io.ErrClosedPipe
	}
	f.s.at = target
	return nil
}

func fastVars() Vars {
	return Vars{
		Vars:    arbitrate.Vars{Idle: 50 * time.Millisecond, LockWindow: 300 * time.Millisecond, Cooldown: 100 * time.Millisecond},
		Poll:    25 * time.Millisecond,
		Confirm: 2 * time.Second,
		Retry:   80 * time.Millisecond,
	}
}

type cluster struct {
	t    *testing.T
	a, b *Node
	akb  *fakeKB
	bkb  *fakeKB
	s    *shared
}

func newCluster(t *testing.T, aTrig, bTrig string) *cluster {
	t.Helper()
	s := &shared{at: 0} // keyboard starts on A (channel 0)
	mk := func(ch int, trig string) (*Node, *fakeKB) {
		cfg := config.Default()
		cfg.Name = "n"
		cfg.Channel = ch
		cfg.Trigger = trig
		cfg.PSK = "test-psk-0123456789"
		cfg.TCPPort = 0
		kb := &fakeKB{s: s, ch: ch}
		n, err := New(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, kb, fastVars())
		if err != nil {
			t.Fatal(err)
		}
		return n, kb
	}
	a, akb := mk(0, aTrig)
	b, bkb := mk(1, bTrig)
	ctx := context.Background()
	a.Start(ctx)
	b.Start(ctx)
	a.ConnectPeer(b.Addr(), "b")
	b.ConnectPeer(a.Addr(), "a")
	t.Cleanup(func() { a.Stop(); b.Stop() })
	time.Sleep(150 * time.Millisecond) // settle presence + peer connections
	return &cluster{t: t, a: a, b: b, akb: akb, bkb: bkb, s: s}
}

func wait(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func at(s *shared) func() int {
	return func() int { s.mu.Lock(); defer s.mu.Unlock(); return s.at }
}

// Happy path: the trackpad host holds the keyboard; B (mouse) triggers and
// A yields after its cooldown.
func TestMouseTakesKeyboardFromTrackpadHost(t *testing.T) {
	c := newCluster(t, config.TriggerTrackpad, config.TriggerMouse)
	if !c.a.KBHere() {
		t.Fatal("A should hold the keyboard")
	}
	time.Sleep(150 * time.Millisecond) // pass startup passive-switch cooldown
	c.b.TriggerSample(time.Now())
	wait(t, "keyboard on B", func() bool { return c.b.KBHere() })
	if v := at(c.s)(); v != 1 {
		t.Fatalf("token should be on channel 1, got %d", v)
	}
}

// Asymmetry: trackpad (prio 100) outranks the holder mouse (50) even while
// the holder is mid-use — the "cut to Mac instantly" guarantee.
func TestTrackpadOutranksHolderMidUse(t *testing.T) {
	c := newCluster(t, config.TriggerMouse, config.TriggerTrackpad)
	c.a.TriggerSample(time.Now()) // holder A had a very recent edge (game)
	c.b.TriggerSample(time.Now())
	wait(t, "keyboard on B despite A's local edge", func() bool { return c.b.KBHere() })
}

// Equal/low priority request must be refused while the holder's own trigger
// was just active, then succeed after the lock window.
func TestLocalEdgeRefusesLowerPrio(t *testing.T) {
	c := newCluster(t, config.TriggerTrackpad, config.TriggerMouse)
	c.a.TriggerSample(time.Now()) // fresh A intent
	time.Sleep(20 * time.Millisecond)
	c.b.TriggerSample(time.Now()) // B wants it, lower prio
	time.Sleep(300 * time.Millisecond)
	if c.b.KBHere() || at(c.s)() != 0 {
		t.Fatal("lower-prio request must not steal during lock window")
	}
	time.Sleep(350 * time.Millisecond) // lock window (300ms) expires
	c.b.TriggerSample(time.Now())
	wait(t, "keyboard on B after lock window", func() bool { return c.b.KBHere() })
}

// A refused request must retry on its own while the user keeps moving: the
// single edge was already spent, so without hot-retry B would sit silent no
// matter how much it moves. Continuous movement = one edge + hotness only.
func TestHotRetryRecoversFromRefusal(t *testing.T) {
	c := newCluster(t, config.TriggerTrackpad, config.TriggerMouse)
	time.Sleep(150 * time.Millisecond) // pass startup passive-switch cooldown
	c.a.TriggerSample(time.Now())      // fresh holder lock (LockWindow 300ms)
	c.b.TriggerSample(time.Now())      // single edge; first give gets refused
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(30 * time.Millisecond):
				c.b.TriggerSample(time.Now()) // keeps retry hot, never re-edges
			}
		}
	}()
	wait(t, "keyboard on B via hot retry without a second edge", func() bool { return c.b.KBHere() })
	close(stop)
}

// Nobody holds the keyboard (dead channel): requests reject, nothing moves,
// and a manual arrival is adopted without any local trigger.
func TestNoHolderThenManualArrival(t *testing.T) {
	c := newCluster(t, config.TriggerTrackpad, config.TriggerMouse)
	c.s.mu.Lock()
	c.s.at = -1 // user pressed F3
	c.s.mu.Unlock()
	wait(t, "both forget keyboard", func() bool { return !c.a.KBHere() && !c.b.KBHere() })
	c.b.TriggerSample(time.Now()) // B asks; A rejects not-holding
	time.Sleep(200 * time.Millisecond)
	if v := at(c.s)(); v != -1 {
		t.Fatalf("nobody may move a keyboard they do not hold, token=%d", v)
	}
	c.s.mu.Lock()
	c.s.at = 1 // manual F2 back
	c.s.mu.Unlock()
	wait(t, "B adopts keyboard without trigger", func() bool { return c.b.KBHere() })
}

// A burst of edges (double trigger) must converge without bouncing.
func TestNoDoublePush(t *testing.T) {
	c := newCluster(t, config.TriggerTrackpad, config.TriggerMouse)
	time.Sleep(150 * time.Millisecond)
	now := time.Now()
	c.b.TriggerSample(now)
	c.b.TriggerSample(now.Add(arbitrate.IdleGap + time.Millisecond))
	wait(t, "keyboard on B", func() bool { return c.b.KBHere() })
	if v := at(c.s)(); v != 1 {
		t.Fatalf("token ended on %d", v)
	}
}

// A wrong PSK must never be able to command a yield.
func TestWrongPSKCannotCommand(t *testing.T) {
	c := newCluster(t, config.TriggerTrackpad, config.TriggerMouse)
	c.s.mu.Lock()
	c.s.at = 0
	c.s.mu.Unlock()
	// attacker speaks valid framing, wrong key
	bad, err := lanDial(c.a.Addr(), "wrong-psk-000000000")
	if err != nil {
		t.Fatal(err)
	}
	defer bad.Close()
	if err := lanGive(bad, 1, 100); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if v := at(c.s)(); v != 0 {
		t.Fatalf("unauthenticated give must not move token, token=%d", v)
	}
}

// countingKB records every Push so duplicate-delivery bugs are observable.
type countingKB struct {
	f  *fakeKB
	mu sync.Mutex
	n  int
}

func (c *countingKB) Present() bool            { return c.f.Present() }
func (c *countingKB) CurrentHost() (int, bool) { return c.f.CurrentHost() }
func (c *countingKB) Push(t int) error {
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
	return c.f.Push(t)
}
func (c *countingKB) pushes() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// A broadcast give arrives on every live connection at once. The holder must
// act on exactly one copy: concurrent HID writes race and fail (real-world:
// two "yielding keyboard" lines, then SetReport 0xe00002bc / "parameter is
// incorrect", then a slow retry cycle — "切换非常慢").
func TestDuplicateGiveNoncePushesOnce(t *testing.T) {
	s := &shared{at: 0}
	kb := &countingKB{f: &fakeKB{s: s, ch: 0}}
	cfg := config.Default()
	cfg.Name, cfg.Channel, cfg.Trigger = "h", 0, config.TriggerTrackpad
	cfg.PSK, cfg.TCPPort = "test-psk-0123456789", 0
	a, err := New(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, kb, fastVars())
	if err != nil {
		t.Fatal(err)
	}
	a.Start(context.Background())
	defer a.Stop()
	time.Sleep(100 * time.Millisecond)

	c1, err := lanDial(a.Addr(), cfg.PSK)
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	c2, err := lanDial(a.Addr(), cfg.PSK)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()

	give := &lan.Frame{Type: lan.TypeGive, Target: 1, Prio: 100, Nonce: lan.NewNonce()}
	if err := c1.Write(give); err != nil {
		t.Fatal(err)
	}
	dup := *give // same nonce, other connection: broadcast duplicate
	if err := c2.Write(&dup); err != nil {
		t.Fatal(err)
	}
	wait(t, "keyboard moved", func() bool { return at(s)() == 1 })
	time.Sleep(150 * time.Millisecond) // give a raced second copy time to misfire
	if n := kb.pushes(); n != 1 {
		t.Fatalf("duplicate give caused %d pushes, want 1", n)
	}
}

// flakyKB refuses the first n pushes, exactly like a keyboard stuck in
// BLE relink when the previous switch is still in flight.
type flakyKB struct {
	mu   sync.Mutex
	n    int  // refusals remaining
	cls  int  // total Push calls
	left bool // a successful push moved the keyboard away
}

// Present models the real contract the new pushRetried relies on: the
// keyboard stays attached until a Push actually lands.
func (f *flakyKB) Present() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.left
}
func (f *flakyKB) CurrentHost() (int, bool) { return -1, false }
func (f *flakyKB) Push(int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cls++
	if f.n > 0 {
		f.n--
		return errors.New("push: write failed: The parameter is incorrect.")
	}
	f.left = true
	return nil
}
func (f *flakyKB) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cls
}

// A push that fails because the keyboard is mid-relink must be retried by
// the holder itself: after the ack is spent both sides otherwise wait on
// each other for tens of seconds ("switch failed" storm in win logs).
func TestPushRetriedSurvivesBusyHID(t *testing.T) {
	kb := &flakyKB{n: 2}
	cfg := config.Default()
	cfg.Name, cfg.Channel, cfg.PSK, cfg.TCPPort = "h", 0, "test-psk-0123456789", 0
	a, err := New(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, kb, fastVars())
	if err != nil {
		t.Fatal(err)
	}
	defer a.Stop()
	if err := a.pushRetried(1); err != nil {
		t.Fatalf("busy HID exhausted retries: %v", err)
	}
	if c := kb.calls(); c != 3 {
		t.Fatalf("push calls = %d, want 3 (two refusals then success)", c)
	}
}

// The holder must keep the radio warm: presence polling that only enumerates
// lets the MX firmware deep-sleep its BLE link, and the next push then stalls
// ("did not appear after ack" storms in the live logs). Every poll while
// holding must be a real HID++ round-trip (CurrentHost).
func TestHolderKeepsRadioWarm(t *testing.T) {
	c := newCluster(t, config.TriggerTrackpad, config.TriggerMouse)
	if !c.a.KBHere() {
		t.Fatal("A should hold the keyboard")
	}
	wait(t, "holder keep-warm reads", func() bool {
		c.akb.mu.Lock()
		defer c.akb.mu.Unlock()
		return c.akb.cw >= 3
	})
	// the non-holder must NOT hammer the device
	if n := c.bkb.cwCalls(); n > 0 {
		t.Fatalf("idle node polled CurrentHost %d times, want 0", n)
	}
}
