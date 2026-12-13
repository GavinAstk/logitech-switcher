// Package node is the platform-independent orchestrator: it wires trigger
// edges, the arbitration decision, LAN requests and the HID++ keyboard
// adapter together. All platform specifics hide behind the Keyboard
// interface; all timing hides behind Vars so cluster tests run in ms.
package node

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GavinAstk/logitech-switcher/internal/arbitrate"
	"github.com/GavinAstk/logitech-switcher/internal/config"
	"github.com/GavinAstk/logitech-switcher/internal/lan"
)

var ErrNoChannel = errors.New("channel not configured")

// Keyboard abstracts the platform HID layer (cgo IOHIDManager on macOS,
// hid.dll on Windows).
//
// Present reflects the local enumeration; adapters MUST collapse enumeration
// errors into the last known state (never flap to absent on a failed query).
// Push performs HID++ setCurrentHost and returns once the write succeeded —
// the device leaving the bus is confirmed later via presence polling, since
// a successful setCurrentHost never gets a reply.
type Keyboard interface {
	Present() bool
	CurrentHost() (int, bool) // 0-based host index, if this host holds the keyboard
	Push(target int) error
}

// Vars bundles every tunable duration.
type Vars struct {
	arbitrate.Vars
	Poll    time.Duration // presence poll interval
	Confirm time.Duration // wait for keyboard to land after ack
	Retry   time.Duration // re-request delay while the trigger stays hot
}

// giveHammer caps one request() hammer: long enough to ride out a full
// reconnect cycle, short enough that a dead cluster logs, not hammers.
const giveHammer = 10 * time.Second

// AliveInterval: presence heartbeat. Doubles as the self-heal heartbeat —
// keep it short so a dead presence is noticed (and healed) fast.
const AliveInterval = 2 * time.Minute

// HeartbeatStaleAfter: if presenceWatch has not logged its heartbeat for
// this long the goroutine is wedged on something — anything (a hung HID
// call outside the guard, a stuck lock, anything). The heartbeat is the
// one line only that goroutine prints, so its silence is unambiguous death
// news; 2026-12-06 20:28 win froze exactly this way with healthy TCP
// (ack still answering) while kbHere stayed stale-true and swallowed every
// local mouse trigger as "already here". main.go self-restarts on it.
const HeartbeatStaleAfter = 6 * time.Minute

// HeartbeatStale reports whether presenceWatch's heartbeat has been silent
// for d — the goroutine is wedged (see HeartbeatStaleAfter). False before
// the first beat ever lands (startup).
func (n *Node) HeartbeatStale(d time.Duration) bool {
	t := n.lastBeatUnix.Load()
	return t != 0 && time.Since(time.Unix(t, 0)) > d
}

// Wedged reports whether the keyboard write path (CurrentHost/Push) is
// hard-wedged: many consecutive write-path timeouts while the link is still
// actively attempted. The leaky hung handles behind a wedged write never
// heal in-process, so main.go self-restarts instead of waiting for the user
// (the manual-restart ritual of 2026-12-05). Present health is deliberately
// excluded — it stays instant even during a wedge. False for unguarded fakes.
func (n *Node) Wedged() bool {
	if g, ok := n.kb.(*guard); ok {
		return g.wedged()
	}
	return false
}

func DefaultVars() Vars {
	return Vars{Vars: arbitrate.DefaultVars(), Poll: time.Second, Confirm: arbitrate.ConfirmWindow, Retry: 750 * time.Millisecond}
}

// Node is one host's agent. Deploy one per machine that can hold the keyboard.
type Node struct {
	log *slog.Logger
	cfg *config.Config
	kb  Keyboard
	V   Vars
	psk []byte

	mu           sync.Mutex
	ch           int // resolved 0-based channel, -1 until known
	kbHere       bool
	edge         arbitrate.EdgeState
	lastEdge     time.Time
	lastActivity time.Time // last real trigger sample; retry hotness window
	retryAt      time.Time // scheduled retryPending due (zero = none pending)
	lastSwitch   time.Time
	lastPrio     int
	pending      map[string]chan *lan.Frame
	seenGives    map[string]time.Time // give nonces already handled: dedup
	inflight     bool
	pushMu       sync.Mutex // one HID push at a time; concurrent pushes race on the device
	// lastBeatUnix: presenceWatch heartbeat wall-clock (atomic so liveness
	// is readable without mu); 0 before the first beat.
	lastBeatUnix atomic.Int64

	ln     net.Listener
	pc     *peerConns
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func New(log *slog.Logger, cfg *config.Config, kb Keyboard, v Vars) (*Node, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if v.Retry <= 0 {
		v.Retry = 750 * time.Millisecond
	}
	psk := []byte(cfg.PSK)
	n := &Node{
		log:     log,
		cfg:     cfg,
		kb:      kb,
		V:       v,
		psk:     psk,
		ch:      cfg.Channel,
		edge:    arbitrate.EdgeState{Idle: v.Idle},
		pending: map[string]chan *lan.Frame{}, seenGives: map[string]time.Time{},
	}
	// The update script kills the old process and starts the new one ~0.7s
	// later; an old process parked in a blocking HID write can hold port
	// 5358 for seconds, and exiting on EADDRINUSE would leave NO listener
	// at all (every give then dies silently — the "worked after I
	// restarted both apps" bug). Retry patiently before giving up.
	var ln net.Listener
	var err error
	for i := range 30 {
		if i > 0 {
			time.Sleep(500 * time.Millisecond)
		}
		ln, err = net.Listen("tcp", net.JoinHostPort("0.0.0.0", strconv.Itoa(cfg.TCPPort)))
		if err == nil {
			break
		}
		if i == 0 || i == 10 {
			log.Warn("listener bind failed, retrying", "attempt", i+1, "err", err)
		}
	}
	if err != nil {
		return nil, err
	}
	n.ln = ln
	n.pc = newPeerConns(log, psk, n.onFrame)
	return n, nil
}

// Addr is the bound TCP address (TCPPort=0 in tests gives an ephemeral one).
func (n *Node) Addr() string { return n.ln.Addr().String() }

// Channel is the resolved 0-based channel of this host.
func (n *Node) Channel() int { n.mu.Lock(); defer n.mu.Unlock(); return n.ch }

// KBHere reports debounced local keyboard presence (tests/observability).
func (n *Node) KBHere() bool { n.mu.Lock(); defer n.mu.Unlock(); return n.kbHere }

// NodeStatus is a lock-free snapshot for UI (status bar) consumption.
type NodeStatus struct {
	Name       string
	Channel    int // 0-based, -1 unknown
	KBHere     bool
	Addr       string
	Peers      []PeerStatus
	LastSwitch time.Time
}

// PeerStatus mirrors internal peer bookkeeping for the UI.
type PeerStatus struct {
	Addr      string
	Name      string
	Connected bool
}

// Status reports current channel, keyboard presence and peer connectivity.
func (n *Node) Status() NodeStatus {
	n.mu.Lock()
	s := NodeStatus{Name: n.cfg.Name, Channel: n.ch, KBHere: n.kbHere,
		Addr: n.ln.Addr().String(), LastSwitch: n.lastSwitch}
	n.mu.Unlock()
	for _, p := range n.pc.snapshot() {
		s.Peers = append(s.Peers, PeerStatus(p))
	}
	return s
}

// SetChannel overrides the channel at runtime (autodetect path). The first
// resolved value (-1 -> n) is written back to the config file so a cold boot
// with the keyboard parked elsewhere still knows its channel.
func (n *Node) SetChannel(ch int) {
	n.mu.Lock()
	first := n.ch < 0 && ch >= 0 && n.cfg.Path != ""
	n.ch = ch
	n.mu.Unlock()
	if first {
		if err := config.PersistChannel(n.cfg.Path, ch); err != nil {
			n.log.Warn("channel persist failed", "err", err)
		}
	}
}

// Start launches the TCP server and presence watcher. ctx cancellation stops
// the server; Stop drains.
func (n *Node) Start(ctx context.Context) {
	ctx, n.cancel = context.WithCancel(ctx)
	n.wg.Add(1)
	go n.serve(ctx)
	n.wg.Add(1)
	go n.presenceWatch(ctx)
	if n.ch < 0 {
		if h, ok := n.kb.CurrentHost(); ok {
			n.SetChannel(h)
			n.log.Info("channel autodetected", "channel", h)
		} else {
			n.log.Warn("channel unknown: keyboard not present; set channel= in config or retry later")
		}
	}
}

func (n *Node) Stop() {
	if n.cancel != nil {
		n.cancel()
	}
	_ = n.ln.Close()
	n.pc.closeAll()
	n.wg.Wait()
}

// ConnectPeer establishes (and keeps alive) a command connection to a peer.
// Idempotent; discovery/static config call it.
func (n *Node) ConnectPeer(addr, name string) { n.pc.ensure(addr, name) }

// ---- trigger ingress -------------------------------------------------------

// TriggerSample feeds one raw "trigger device produced real activity"
// sample; the adapter already filtered zero-delta reports. Edge detection
// lives here so the timing rule is shared and unit-tested.
func (n *Node) TriggerSample(now time.Time) {
	n.mu.Lock()
	n.lastActivity = now
	fire := n.edge.Sample(now)
	if fire {
		n.lastEdge = now
	}
	have := n.kbHere
	ch := n.ch
	n.mu.Unlock()
	if !fire {
		return
	}
	if have {
		n.log.Debug("edge ignored: keyboard already here")
		return
	}
	if ch < 0 {
		n.log.Warn("edge ignored: local channel unknown")
		return
	}
	n.mu.Lock()
	ok := arbitrate.ShouldRequestV(n.V.Vars, time.Since(n.lastSwitch), n.cfg.TriggerPrio, n.lastPrio)
	n.mu.Unlock()
	if !ok {
		n.log.Info("request suppressed by cooldown", "since_switch", time.Since(n.lastSwitch))
		n.armRetry() // the edge is spent; keep the intent alive while hot
		return
	}
	go n.request()
}

// request hammers give at every live connection every millisecond until the
// outcome is known. On a LAN a 60-byte frame at 1 kHz is 0.002% of a 2.5G
// link — the holder dedups by nonce, so a thousand copies still commit once.
// There is no "wait 2s and hope": a reconnect inside the hammer window is
// used by the very next tick.
func (n *Node) request() {
	n.mu.Lock()
	if n.inflight {
		n.mu.Unlock()
		return
	}
	n.inflight = true
	ch := n.ch
	prio := n.cfg.TriggerPrio
	n.mu.Unlock()
	defer func() {
		n.mu.Lock()
		n.inflight = false
		n.mu.Unlock()
	}()

	nonce := lan.NewNonce()
	rep := make(chan *lan.Frame, 1)
	n.mu.Lock()
	n.pending[nonce] = rep
	n.mu.Unlock()
	defer func() {
		n.mu.Lock()
		delete(n.pending, nonce)
		n.mu.Unlock()
	}()

	t0 := time.Now()
	frame := &lan.Frame{Type: lan.TypeGive, Target: ch, Prio: prio, Nonce: nonce}
	n.log.Info("give requested", "target", ch, "prio", prio)

	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	deadline := time.NewTimer(giveHammer)
	defer deadline.Stop()
	announced, acked := false, false
	for !acked {
		select {
		case f := <-rep:
			if f != nil && f.Type == lan.TypeReject {
				n.log.Info("give rejected", "reason", f.R)
				if f.R == arbitrate.RejectCooldown.String() || f.R == arbitrate.RejectLocalRecent.String() {
					n.armRetry() // holder busy right now; retry while our trigger stays hot
				}
				return
			}
			acked = true
			n.log.Info("give acked", "in", time.Since(t0).Round(time.Millisecond))
		case <-tick.C:
			n.mu.Lock()
			here := n.kbHere
			n.mu.Unlock()
			if here {
				return // the keyboard landed by another path mid-hammer
			}
			if n.pc.broadcast(frame) > 0 {
				announced = true
			}
		case <-deadline.C:
			if announced {
				n.log.Warn("give abandoned: no ack from any peer", "for", giveHammer)
			} else {
				n.log.Warn("give abandoned: no peers connected", "for", giveHammer)
			}
			n.armRetry() // hot triggers keep re-arming; abandonment is per-request, not per-intent
			return
		}
	}

	// An ack means some holder is pushing toward us. Cooldown starts NOW so
	// the trigger that caused the switch cannot immediately re-request.
	n.mu.Lock()
	n.lastSwitch = time.Now()
	n.lastPrio = prio
	n.mu.Unlock()
	n.confirm(n.V.Confirm)
}

// armRetry schedules one retryPending pass (deduplicated): the intent from
// a suppressed edge or a refused give is not lost — it waits out the holder's
// lock window without needing a fresh physical edge.
func (n *Node) armRetry() {
	n.mu.Lock()
	if !n.retryAt.IsZero() && time.Until(n.retryAt) > 0 {
		n.mu.Unlock()
		return
	}
	n.retryAt = time.Now().Add(n.V.Retry)
	due := n.retryAt
	n.mu.Unlock()
	time.AfterFunc(time.Until(due), n.retryPending)
}

// retryPending re-requests iff the user is STILL at this machine: hot means
// a real (non-zero-delta) trigger sample arrived within 2*Idle. Movement
// keeps refreshing it at device poll rate; a single abandoned wiggle goes
// cold and the retry loop dies on its own.
func (n *Node) retryPending() {
	n.mu.Lock()
	n.retryAt = time.Time{}
	hot := !n.lastActivity.IsZero() && time.Since(n.lastActivity) <= 2*n.V.Idle
	have, ch := n.kbHere, n.ch
	ok := hot && !have && ch >= 0
	req := ok && arbitrate.ShouldRequestV(n.V.Vars, time.Since(n.lastSwitch), n.cfg.TriggerPrio, n.lastPrio)
	n.mu.Unlock()
	switch {
	case req:
		go n.request()
	case hot && !have:
		n.armRetry() // still inside a gate (own cooldown / holder not asked yet); keep waiting
	}
}

// confirm waits for the keyboard to actually show up locally; one retry.
// An ack is a commitment: the holder stopped fighting and WILL push. On
// win the physical handover was measured lagging the ack by ~24s (a BLE
// relink stalls the HID push long after the promise), so the second wait
// rides that out instead of declaring failure mid-handover — the old
// 8s+8s window expired while the yield was still in flight, forcing the
// user to click a second time.
func (n *Node) confirm(dur time.Duration) {
	for attempt, wait := range []time.Duration{dur, 50 * time.Second} {
		if n.waitKeyboard(wait) {
			n.log.Info("keyboard arrived", "attempt", attempt+1)
			n.mu.Lock()
			n.edge.Reset()
			n.mu.Unlock()
			return
		}
		n.log.Warn("keyboard did not appear after ack", "attempt", attempt+1, "waited", wait)
	}
	n.log.Error("switch failed: keyboard never confirmed on this host")
	// The holder ACKed but its push landed late (BLE sleep latency on MX
	// links) or silently failed. Do NOT wait for a fresh physical edge —
	// a hot intent re-requests in 750ms and keeps banging on the device
	// until it lands; it dies on its own when the user walks away.
	n.armRetry()
}

func (n *Node) waitKeyboard(dur time.Duration) bool {
	deadline := time.Now().Add(dur)
	for time.Now().Before(deadline) {
		if n.KBHere() {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return n.KBHere()
}

// ---- presence --------------------------------------------------------------

func (n *Node) presenceWatch(ctx context.Context) {
	defer n.wg.Done()
	misses := 0
	prev := n.KBHere()
	lastBeat := time.Time{}
	for {
		here := n.kb.Present()
		if here {
			misses = 0
			// Keep-warm: Present() is enumeration only — the radio never
			// hears it, so the MX firmware deep-sleeps its link and the
			// next setCurrentHost write stalls for seconds. One real HID++
			// round-trip per poll resets the idle timer. Gated on kbHere:
			// ONLY the confirmed holder may touch the radio. An ungated
			// read fires while presence is still debouncing and, with a
			// flapping peer link, wakes the keyboard onto whichever host
			// asked last — visible as the keyboard hopping hosts by itself.
			if n.KBHere() {
				n.kb.CurrentHost()
			}
		} else {
			misses++
		}
		// Debounce: BLE enumeration flaps; require 2 consecutive absences.
		stable := here || misses >= 2
		if stable && here != prev {
			n.mu.Lock()
			n.kbHere = here
			if here {
				// Any arrival (ours or a manual Easy-Switch press) marks a
				// switch instant; PassiveSwitchPrio suppresses local edges
				// during cooldown so we never bounce back.
				n.lastSwitch = time.Now()
				n.lastPrio = arbitrate.PassiveSwitchPrio
			}
			n.mu.Unlock()
			prev = here
			if here {
				n.log.Info("keyboard arrived on this host")
			} else {
				n.log.Info("keyboard left this host")
			}
		} else if stable {
			n.mu.Lock()
			n.kbHere = here
			n.mu.Unlock()
		}
		if time.Since(lastBeat) >= AliveInterval {
			// Liveness + ground truth: proves this goroutine is cycling and
			// what presence currently sees. A log whose last line is older
			// than AliveInterval means the process is wedged, full stop.
			lastBeat = time.Now()
			n.lastBeatUnix.Store(lastBeat.Unix())
			n.mu.Lock()
			ch := n.ch
			n.mu.Unlock()
			n.log.Info("alive", "kb_here", prev, "channel", ch)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(n.V.Poll):
		}
	}
}

// ---- LAN ingress -----------------------------------------------------------

func (n *Node) serve(ctx context.Context) {
	defer n.wg.Done()
	for {
		c, err := n.ln.Accept()
		if err != nil {
			return // listener closed
		}
		go n.pc.serveConn(lan.NewConn(c, n.psk))
	}
}

// onFrame is called by peerConns for every authenticated inbound frame.
func (n *Node) onFrame(c *lan.Conn, f *lan.Frame) {
	switch f.Type {
	case lan.TypeGive:
		// A give may arrive on several conns at once (broadcast); only the
		// first copy per nonce may act — two concurrent Pushes on the HID
		// device race and fail (0xe00002bc / "parameter is incorrect").
		if !n.firstSeenGive(f.Nonce) {
			return
		}
		go n.handleGive(c, f)
	case lan.TypeAck, lan.TypeReject:
		if f.Nonce != "" {
			n.mu.Lock()
			rep := n.pending[f.Nonce]
			n.mu.Unlock()
			select {
			case rep <- f:
			default:
			}
		}
	case lan.TypePing:
		// Answer with pong, never another ping: a ping-shaped reply is
		// indistinguishable from a fresh ping and gets answered in turn —
		// a self-sustaining flood at full wire speed (observed: ~1 MB/s
		// per connection each way, 15-18% CPU, forever).
		_ = c.Write(&lan.Frame{Type: lan.TypePong})
	case lan.TypePong:
		// liveness proof; merely reading it refreshed the read deadline
	case lan.TypeHello, lan.TypeKB:
		// informational; authoritative answers come from handleGive
	}
}

// firstSeenGive reports whether this nonce is new, recording it if so. The
// window matches ReadFrame's skew bound, so a replay outside it is already
// refused upstream.
func (n *Node) firstSeenGive(nonce string) bool {
	if nonce == "" {
		return true // pre-dedup senders: act on every copy like before
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	now := time.Now()
	for k, t := range n.seenGives {
		if now.Sub(t) > 3*time.Minute {
			delete(n.seenGives, k)
		}
	}
	if _, dup := n.seenGives[nonce]; dup {
		return false
	}
	n.seenGives[nonce] = now
	return true
}

// handleGive is the holder-side path: Decide, answer, push.
func (n *Node) handleGive(c *lan.Conn, f *lan.Frame) {
	n.mu.Lock()
	ch := n.ch
	d := arbitrate.DecideV(n.V.Vars, n.kbHere, f.Prio, n.cfg.TriggerPrio,
		time.Since(n.lastEdge), time.Since(n.lastSwitch))
	if d == arbitrate.Ack && f.Target == ch {
		d = arbitrate.RejectNotHolding // already on the wanted channel
	}
	n.mu.Unlock()

	if d != arbitrate.Ack {
		_ = c.Write(&lan.Frame{Type: lan.TypeReject, R: d.String(), Nonce: f.Nonce})
		n.log.Info("give rejected", "peer", c.RemoteAddr(), "reason", d)
		return
	}
	if err := c.Write(&lan.Frame{Type: lan.TypeAck, Nonce: f.Nonce}); err != nil {
		return
	}
	n.log.Info("yielding keyboard", "to_channel", f.Target, "peer", c.RemoteAddr())
	n.mu.Lock()
	n.lastSwitch = time.Now()
	n.lastPrio = f.Prio
	n.mu.Unlock()
	pushStart := time.Now()
	if err := n.pushRetried(f.Target); err != nil {
		n.log.Error("push failed", "err", err, "after", time.Since(pushStart).Round(time.Millisecond))
		n.mu.Lock()
		n.lastSwitch = time.Time{}
		n.mu.Unlock()
	} else if d := time.Since(pushStart); d > time.Second {
		// The ACK is a promise; the physical push (BLE HID write) is what
		// drags — ~24s observed. Slow landings must be visible in the log
		// so requester-side wait windows track real numbers.
		n.log.Warn("push landed slowly", "in", d.Round(time.Millisecond))
	}
}

// pushRetried serialises and retries the HID push until the keyboard has
// actually left this host (or a hard deadline). A successful write is NOT
// proof of handover: measured on win, the stack accepted the switch
// command and the MX Keys link — asleep — executed it 43s later. Hammering
// the device link each second forces the BLE stack to page the keyboard
// now instead of letting a queued write age out. The late-execution risk
// the old 5x400ms window was guarding against ("keyboard jumps by itself")
// is inherent to the queued write either way — the first accepted push
// already carries it; stopping early only adds a second user click.
// The loop therefore runs only while the keyboard is STILL here: the
// moment it leaves, the promise is kept and we stop.
func (n *Node) pushRetried(target int) error {
	n.pushMu.Lock()
	defer n.pushMu.Unlock()
	deadline := time.Now().Add(45 * time.Second)
	var err error
	for first := true; time.Now().Before(deadline); first = false {
		if !first {
			time.Sleep(time.Second)
		}
		if !n.kb.Present() {
			return nil
		}
		err = n.kb.Push(target)
	}
	if !n.kb.Present() {
		return nil
	}
	if err == nil {
		err = errors.New("keyboard still attached after 45s of pushes")
	}
	return err
}
